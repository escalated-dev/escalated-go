package migrations_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/migrations"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/store"
	"github.com/escalated-dev/escalated-go/ticketaccess"
)

func TestTicketAccessUpgradeAndCustomPrefixes(t *testing.T) {
	for _, prefix := range []string{"access_", "Mixed_"} {
		t.Run(prefix, func(t *testing.T) {
			db := testdb.Open(t)
			migrate := func() error {
				if testdb.Driver(t) == "postgres" {
					return migrations.Migrate(db, prefix)
				}
				return migrations.MigrateSQLite(db, prefix)
			}
			if err := migrate(); err != nil {
				t.Fatal(err)
			}
			// Reconstruct the previous nullable-column-free schema in this isolated fixture.
			for _, query := range []string{
				"DROP INDEX " + prefix + "tickets_account_idx", "DROP INDEX " + prefix + "sla_targets_idx",
				"ALTER TABLE " + prefix + "tickets DROP COLUMN account_type", "ALTER TABLE " + prefix + "tickets DROP COLUMN account_id",
				"ALTER TABLE " + prefix + "sla_policies DROP COLUMN department_id", "ALTER TABLE " + prefix + "sla_policies DROP COLUMN ticket_type",
				"DROP TABLE " + prefix + "department_agent",
				"INSERT INTO " + prefix + "tickets (reference,subject,description) VALUES ('OLD-1','Old ticket','Details')",
			} {
				if _, err := db.Exec(query); err != nil {
					t.Fatalf("%s: %v", query, err)
				}
			}
			if err := migrate(); err != nil {
				t.Fatal(err)
			}
			if err := migrate(); err != nil {
				t.Fatalf("second upgrade: %v", err)
			}
			var subject string
			var account sql.NullString
			if err := db.QueryRow("SELECT subject,account_id FROM "+prefix+"tickets WHERE reference='OLD-1'").Scan(&subject, &account); err != nil || subject != "Old ticket" || account.Valid {
				t.Fatalf("legacy row: %s %v %v", subject, account, err)
			}
			var s store.Store
			if testdb.Driver(t) == "postgres" {
				s = store.NewPostgresStore(db, prefix)
			} else {
				s = store.NewSQLiteStore(db, prefix)
			}
			department := &models.Department{Name: "Own", Slug: "own", IsActive: true}
			if err := s.CreateDepartment(context.Background(), department); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(sqldialect.Rebind(db, "INSERT INTO "+prefix+"department_agent(department_id,agent_id) VALUES (?,?)"), department.ID, "agent-uuid"); err != nil {
				t.Fatal(err)
			}
			kind, id := "Company", "ABC"
			ticket := &models.Ticket{Subject: "Scoped", Description: "Details", TicketType: "question", DepartmentID: &department.ID, AccountType: &kind, AccountID: &id}
			if err := s.CreateTicket(context.Background(), ticket); err != nil {
				t.Fatal(err)
			}
			policy, err := ticketaccess.New(db, prefix, ticketaccess.Options{Visibility: "department"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, _ := policy.ForUser(context.Background(), ticketaccess.User{ID: "agent-uuid", Agent: true})
			if list, total, err := s.ListTickets(ctx, models.TicketFilters{}); err != nil || total != 1 || len(list) != 1 || list[0].ID != ticket.ID {
				t.Fatalf("prefixed scope: %d %v", total, err)
			}
			var scopedCount int
			if err := ticketaccess.QueryRowContext(ctx, db, "SELECT COUNT(*) FROM escalated_tickets").Scan(&scopedCount); err != nil || scopedCount != 1 {
				t.Fatalf("direct prefixed query: %d %v", scopedCount, err)
			}
			admin, _ := policy.ForUser(ctx, ticketaccess.User{ID: "admin", Admin: true})
			if err := ticketaccess.QueryRowContext(admin, db, "SELECT COUNT(*) FROM escalated_tickets").Scan(&scopedCount); err != nil || scopedCount != 2 {
				t.Fatalf("admin prefixed query: %d %v", scopedCount, err)
			}
			var count int
			if err := db.QueryRow(sqldialect.Rebind(db, "SELECT COUNT(*) FROM "+prefix+"tickets WHERE account_type=? AND account_id=?"), kind, "abc").Scan(&count); err != nil || count != 0 {
				t.Fatalf("account collation: %d %v", count, err)
			}
		})
	}
}

// The snooze columns are added to an existing tickets table, and the stores
// keep what a snooze writes.
func TestSnoozeColumnsUpgradeAndRoundTrip(t *testing.T) {
	db := testdb.Open(t)
	prefix := "snooze_"
	migrate := func() error {
		if testdb.Driver(t) == "postgres" {
			return migrations.Migrate(db, prefix)
		}
		return migrations.MigrateSQLite(db, prefix)
	}
	if err := migrate(); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"snoozed_until", "snoozed_by", "status_before_snooze"} {
		if _, err := db.Exec("ALTER TABLE " + prefix + "tickets DROP COLUMN " + column); err != nil {
			t.Fatalf("drop %s: %v", column, err)
		}
	}
	if err := migrate(); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if err := migrate(); err != nil {
		t.Fatalf("second upgrade: %v", err)
	}
	var s store.Store
	if testdb.Driver(t) == "postgres" {
		s = store.NewPostgresStore(db, prefix)
	} else {
		s = store.NewSQLiteStore(db, prefix)
	}
	ctx := context.Background()
	ticket := &models.Ticket{Subject: "Later", Description: "Details", TicketType: "question"}
	if err := s.CreateTicket(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	by := models.UserID("7")
	before := models.StatusInProgress
	ticket.Status, ticket.SnoozedUntil, ticket.SnoozedBy, ticket.StatusBeforeSnooze = models.StatusSnoozed, &until, &by, &before
	if err := s.UpdateTicket(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTicketByReference(ctx, ticket.Reference)
	if err != nil || got == nil {
		t.Fatalf("reload: %v", err)
	}
	if got.SnoozedUntil == nil || !got.SnoozedUntil.Equal(until) || got.SnoozedBy == nil || *got.SnoozedBy != by || got.StatusBeforeSnooze == nil || *got.StatusBeforeSnooze != before {
		t.Fatalf("snooze fields %v %v %v", got.SnoozedUntil, got.SnoozedBy, got.StatusBeforeSnooze)
	}
	due, err := s.ListSnoozedDueBefore(ctx, until.Add(time.Minute))
	if err != nil || len(due) != 1 || due[0].ID != ticket.ID {
		t.Fatalf("due: %v %v", due, err)
	}
}

// Every package table is found under the configured prefix, whether the query
// has the default prefix or already the configured one.
func TestQueriesFindEveryTableWithAnyPrefix(t *testing.T) {
	db := testdb.Open(t)
	list, migrate := `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'escalated_%'`, migrations.MigrateSQLite
	if testdb.Driver(t) == "postgres" {
		list, migrate = `SELECT tablename FROM pg_tables WHERE schemaname = current_schema() AND tablename LIKE 'escalated_%'`, migrations.Migrate
	}
	rows, err := db.Query(list)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, strings.TrimPrefix(name, "escalated_"))
	}
	if err := rows.Close(); err != nil || len(tables) == 0 {
		t.Fatalf("%d tables: %v", len(tables), err)
	}
	for _, prefix := range []string{"desk_", "esc", "escalated_desk_", "escalated_side_"} {
		if err := migrate(db, prefix); err != nil {
			t.Fatal(err)
		}
		policy, err := ticketaccess.New(db, prefix, ticketaccess.Options{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := policy.ForUser(context.Background(), ticketaccess.User{ID: "1", Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, table := range tables {
			// Only the table with the configured prefix has this column.
			if _, err := db.Exec("ALTER TABLE " + prefix + table + " ADD COLUMN ours INTEGER"); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"escalated_" + table, prefix + table} {
				var n int
				if err := ticketaccess.QueryRowContext(ctx, db, "SELECT COUNT(ours) FROM "+name).Scan(&n); err != nil {
					t.Errorf("prefix %s, %s: %v", prefix, name, err)
				}
			}
		}
	}
}
