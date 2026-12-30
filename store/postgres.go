package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/escalated-dev/escalated-go/internal/mailreceipt"
	"github.com/escalated-dev/escalated-go/ticketaccess"

	"github.com/escalated-dev/escalated-go/models"
)

// PostgresStore implements Store using a PostgreSQL database.
type PostgresStore struct {
	access *ticketaccess.Access
	db     *sql.DB
	prefix string
}

// NewPostgresStore creates a new PostgreSQL-backed store.
func NewPostgresStore(db *sql.DB, tablePrefix string) *PostgresStore {
	return &PostgresStore{db: db, prefix: tablePrefix}
}

func (s *PostgresStore) t(name string) string {
	return s.prefix + name
}

// --- Tickets ---

// CreateTicket inserts t. A reference it generates is retried when already
// taken; see insertTicket.
func (s *PostgresStore) CreateTicket(ctx context.Context, t *models.Ticket) error {
	if s.access != nil && t.AccountType == nil && t.AccountID == nil && t.RequesterType != nil && t.RequesterID != nil {
		account, err := s.access.ResolveAccount(ctx, ticketaccess.Reference{Kind: "requester", Type: *t.RequesterType, ID: string(*t.RequesterID)})
		if err != nil {
			return err
		}
		if account != nil {
			t.AccountType = &account.Type
			t.AccountID = &account.ID
		}
	}
	now := time.Now()
	if s.access == nil || !s.access.Options.TargetedSLAs || t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.UpdatedAt = now

	q := fmt.Sprintf(`INSERT INTO %s
		(reference, subject, description, status, priority, ticket_type, account_type, account_id,
		 requester_type, requester_id, guest_name, guest_email, guest_token, contact_id,
		 assigned_to, department_id, sla_policy_id, merged_into_id,
		 sla_first_response_due_at, sla_resolution_due_at, sla_breached,
		 first_response_at, resolved_at, closed_at, metadata, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27)`, s.t("tickets"))

	return insertTicket(t, s.prefix, func() (err error) {
		t.ID, err = mailreceipt.Insert(ctx, s.db, 0, false, q,
			t.Reference, t.Subject, t.Description, t.Status, t.Priority, t.TicketType, t.AccountType, t.AccountID,
			t.RequesterType, t.RequesterID, t.GuestName, t.GuestEmail, t.GuestToken, t.ContactID,
			t.AssignedTo, t.DepartmentID, t.SLAPolicyID, t.MergedIntoID,
			t.SLAFirstResponseDueAt, t.SLAResolutionDueAt, t.SLABreached,
			t.FirstResponseAt, t.ResolvedAt, t.ClosedAt, t.Metadata, t.CreatedAt, t.UpdatedAt,
		)
		return err
	})
}

func (s *PostgresStore) GetTicket(ctx context.Context, id int64) (*models.Ticket, error) {
	q := fmt.Sprintf(`SELECT id, reference, subject, description, status, priority, ticket_type, account_type, account_id,
		requester_type, requester_id, guest_name, guest_email, guest_token, contact_id,
		assigned_to, department_id, sla_policy_id, merged_into_id,
		sla_first_response_due_at, sla_resolution_due_at, sla_breached,
		first_response_at, resolved_at, closed_at, metadata, created_at, updated_at, ticket_status_id,
		snoozed_until, snoozed_by, status_before_snooze
		FROM %s WHERE id = $1`, s.t("tickets"))

	t := &models.Ticket{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&t.ID, &t.Reference, &t.Subject, &t.Description, &t.Status, &t.Priority, &t.TicketType, &t.AccountType, &t.AccountID,
		&t.RequesterType, &t.RequesterID, &t.GuestName, &t.GuestEmail, &t.GuestToken, &t.ContactID,
		&t.AssignedTo, &t.DepartmentID, &t.SLAPolicyID, &t.MergedIntoID,
		&t.SLAFirstResponseDueAt, &t.SLAResolutionDueAt, &t.SLABreached,
		&t.FirstResponseAt, &t.ResolvedAt, &t.ClosedAt, &t.Metadata, &t.CreatedAt, &t.UpdatedAt, &t.TicketStatusID,
		&t.SnoozedUntil, &t.SnoozedBy, &t.StatusBeforeSnooze,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

func (s *PostgresStore) GetTicketByReference(ctx context.Context, ref string) (*models.Ticket, error) {
	q := fmt.Sprintf(`SELECT id, reference, subject, description, status, priority, ticket_type, account_type, account_id,
		requester_type, requester_id, guest_name, guest_email, guest_token, contact_id,
		assigned_to, department_id, sla_policy_id, merged_into_id,
		sla_first_response_due_at, sla_resolution_due_at, sla_breached,
		first_response_at, resolved_at, closed_at, metadata, created_at, updated_at, ticket_status_id,
		snoozed_until, snoozed_by, status_before_snooze
		FROM %s WHERE reference = $1`, s.t("tickets"))

	t := &models.Ticket{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, ref).Scan(
		&t.ID, &t.Reference, &t.Subject, &t.Description, &t.Status, &t.Priority, &t.TicketType, &t.AccountType, &t.AccountID,
		&t.RequesterType, &t.RequesterID, &t.GuestName, &t.GuestEmail, &t.GuestToken, &t.ContactID,
		&t.AssignedTo, &t.DepartmentID, &t.SLAPolicyID, &t.MergedIntoID,
		&t.SLAFirstResponseDueAt, &t.SLAResolutionDueAt, &t.SLABreached,
		&t.FirstResponseAt, &t.ResolvedAt, &t.ClosedAt, &t.Metadata, &t.CreatedAt, &t.UpdatedAt, &t.TicketStatusID,
		&t.SnoozedUntil, &t.SnoozedBy, &t.StatusBeforeSnooze,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

func (s *PostgresStore) GetTicketByGuestToken(ctx context.Context, token string) (*models.Ticket, error) {
	q := fmt.Sprintf(`SELECT id, reference, subject, description, status, priority, ticket_type, account_type, account_id,
		requester_type, requester_id, guest_name, guest_email, guest_token, contact_id,
		assigned_to, department_id, sla_policy_id, merged_into_id,
		sla_first_response_due_at, sla_resolution_due_at, sla_breached,
		first_response_at, resolved_at, closed_at, metadata, created_at, updated_at, ticket_status_id,
		snoozed_until, snoozed_by, status_before_snooze
		FROM %s WHERE guest_token = $1`, s.t("tickets"))

	t := &models.Ticket{}
	var metadata []byte
	err := ticketaccess.QueryRowContext(ctx, s.db, q, token).Scan(
		&t.ID, &t.Reference, &t.Subject, &t.Description, &t.Status, &t.Priority, &t.TicketType, &t.AccountType, &t.AccountID,
		&t.RequesterType, &t.RequesterID, &t.GuestName, &t.GuestEmail, &t.GuestToken, &t.ContactID,
		&t.AssignedTo, &t.DepartmentID, &t.SLAPolicyID, &t.MergedIntoID,
		&t.SLAFirstResponseDueAt, &t.SLAResolutionDueAt, &t.SLABreached,
		&t.FirstResponseAt, &t.ResolvedAt, &t.ClosedAt, &metadata, &t.CreatedAt, &t.UpdatedAt, &t.TicketStatusID,
		&t.SnoozedUntil, &t.SnoozedBy, &t.StatusBeforeSnooze,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if metadata != nil {
		t.Metadata = metadata
	}
	return t, err
}

func (s *PostgresStore) UpdateTicket(ctx context.Context, t *models.Ticket) error {
	if ticketaccess.Current(ctx) != nil {
		current, err := s.GetTicket(ctx, t.ID)
		if err != nil {
			return err
		}
		if current == nil {
			return sql.ErrNoRows
		}
	}
	stmt := s.ticketUpdate(t)
	_, err := ticketaccess.ExecContext(ctx, s.db, stmt.Query, stmt.Args...)
	return err
}

// ticketUpdate is the statement of UpdateTicket.
func (s *PostgresStore) ticketUpdate(t *models.Ticket) ticketaccess.Statement {
	t.UpdatedAt = time.Now()
	q := fmt.Sprintf(`UPDATE %s SET
		subject=$1, description=$2, status=$3, priority=$4, ticket_type=$5, account_type=$6, account_id=$7,
		assigned_to=$8, department_id=$9, sla_policy_id=$10, merged_into_id=$11,
		sla_first_response_due_at=$12, sla_resolution_due_at=$13, sla_breached=$14,
		first_response_at=$15, resolved_at=$16, closed_at=$17, metadata=$18, updated_at=$19,
		ticket_status_id=$20, snoozed_until=$21, snoozed_by=$22, status_before_snooze=$23
		WHERE id=$24`, s.t("tickets"))

	return ticketaccess.Statement{Query: q, Args: []any{
		t.Subject, t.Description, t.Status, t.Priority, t.TicketType, t.AccountType, t.AccountID,
		t.AssignedTo, t.DepartmentID, t.SLAPolicyID, t.MergedIntoID,
		t.SLAFirstResponseDueAt, t.SLAResolutionDueAt, t.SLABreached,
		t.FirstResponseAt, t.ResolvedAt, t.ClosedAt, t.Metadata, t.UpdatedAt,
		t.TicketStatusID, t.SnoozedUntil, t.SnoozedBy, t.StatusBeforeSnooze,
		t.ID,
	}}
}

func (s *PostgresStore) ListTickets(ctx context.Context, f models.TicketFilters) ([]*models.Ticket, int, error) {
	var where []string
	var args []any
	argN := 1

	addFilter := func(clause string, val any) {
		where = append(where, fmt.Sprintf(clause, argN))
		args = append(args, val)
		argN++
	}

	if f.AccountType != nil || f.AccountID != nil {
		if f.AccountType == nil || f.AccountID == nil || *f.AccountType == "" || *f.AccountID == "" {
			where = append(where, "1=0")
		} else {
			where = append(where, fmt.Sprintf("account_type = $%d AND account_id = $%d", len(args)+1, len(args)+2))
			args = append(args, *f.AccountType, *f.AccountID)
			argN += 2
		}
	}

	if f.Status != nil {
		addFilter("status = $%d", *f.Status)
	}
	if f.TicketStatusID != nil {
		addFilter("ticket_status_id = $%d", *f.TicketStatusID)
	}
	if f.Priority != nil {
		addFilter("priority = $%d", *f.Priority)
	}
	if f.TicketType != nil {
		addFilter("ticket_type = $%d", *f.TicketType)
	}
	if f.DepartmentID != nil {
		addFilter("department_id = $%d", *f.DepartmentID)
	}
	if f.AssignedTo != nil {
		addFilter("assigned_to = $%d", *f.AssignedTo)
	}
	if f.RequesterID != nil {
		addFilter("requester_id = $%d", *f.RequesterID)
	}
	if f.Unassigned {
		where = append(where, "assigned_to IS NULL")
	}
	if f.ExcludeSnoozed {
		where = append(where, fmt.Sprintf("status <> %d", models.StatusSnoozed))
	}
	if f.SLABreached != nil && *f.SLABreached {
		where = append(where, "sla_breached = TRUE")
	}
	if f.Search != "" {
		clause := fmt.Sprintf("(subject ILIKE $%d OR description ILIKE $%d OR reference ILIKE $%d)", argN, argN+1, argN+2)
		where = append(where, clause)
		like := "%" + f.Search + "%"
		args = append(args, like, like, like)
		argN += 3
	}
	if f.Open {
		where = append(where, "status IN "+models.OpenStatusSQL())
	}
	if f.SLAAtRisk {
		by := time.Now().Add(models.SLAAtRiskWindow)
		if f.SLAAtRiskBy != nil {
			by = *f.SLAAtRiskBy
		}
		where = append(where, fmt.Sprintf("status IN %s AND (sla_breached = TRUE OR (first_response_at IS NULL AND sla_first_response_due_at <= $%d) OR sla_resolution_due_at <= $%d)",
			models.OpenStatusSQL(), argN, argN))
		args = append(args, by)
		argN++
	}
	if f.ResolvedSince != nil {
		addFilter("resolved_at >= $%d", *f.ResolvedSince)
	}
	if f.UpdatedSince != nil {
		addFilter("updated_at >= $%d", *f.UpdatedSince)
	}
	if !f.UnreadFor.Empty() {
		marker := fmt.Sprintf("$%d", argN)
		where = append(where, unreadClause(s.t("tickets"), s.t("ticket_reads"), marker, marker))
		args = append(args, string(f.UnreadFor))
		argN++
	}

	whereStr := ""
	if len(where) > 0 {
		whereStr = " WHERE " + strings.Join(where, " AND ")
	}

	// Count
	countQ := fmt.Sprintf("SELECT COUNT(*) FROM %s%s", s.t("tickets"), whereStr)
	var total int
	if err := ticketaccess.QueryRowContext(ctx, s.db, countQ, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if f.CountOnly {
		return nil, total, nil
	}

	// Sort
	sortBy := "created_at"
	switch f.SortBy {
	case "id", "reference", "subject", "status", "priority", "ticket_type", "created_at", "updated_at":
		sortBy = f.SortBy
	}
	sortOrder := "DESC"
	if f.SortOrder == "asc" {
		sortOrder = "ASC"
	}

	limit := 50
	if f.Limit > 0 && f.Limit <= 200 {
		limit = f.Limit
	}

	q := fmt.Sprintf(`SELECT id, reference, subject, description, status, priority, ticket_type, account_type, account_id,
		requester_type, requester_id, guest_name, guest_email, guest_token, contact_id,
		assigned_to, department_id, sla_policy_id, merged_into_id,
		sla_first_response_due_at, sla_resolution_due_at, sla_breached,
		first_response_at, resolved_at, closed_at, metadata, created_at, updated_at, ticket_status_id,
		snoozed_until, snoozed_by, status_before_snooze
		FROM %s%s ORDER BY %s %s LIMIT %d OFFSET %d`,
		s.t("tickets"), whereStr, sortBy, sortOrder, limit, f.Offset)

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var tickets []*models.Ticket
	for rows.Next() {
		t := &models.Ticket{}
		if err := rows.Scan(
			&t.ID, &t.Reference, &t.Subject, &t.Description, &t.Status, &t.Priority, &t.TicketType, &t.AccountType, &t.AccountID,
			&t.RequesterType, &t.RequesterID, &t.GuestName, &t.GuestEmail, &t.GuestToken, &t.ContactID,
			&t.AssignedTo, &t.DepartmentID, &t.SLAPolicyID, &t.MergedIntoID,
			&t.SLAFirstResponseDueAt, &t.SLAResolutionDueAt, &t.SLABreached,
			&t.FirstResponseAt, &t.ResolvedAt, &t.ClosedAt, &t.Metadata, &t.CreatedAt, &t.UpdatedAt, &t.TicketStatusID,
			&t.SnoozedUntil, &t.SnoozedBy, &t.StatusBeforeSnooze,
		); err != nil {
			return nil, 0, err
		}
		tickets = append(tickets, t)
	}
	return tickets, total, rows.Err()
}

func (s *PostgresStore) DeleteTicket(ctx context.Context, id int64) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.t("tickets"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

// --- Replies ---

func (s *PostgresStore) CreateReply(ctx context.Context, r *models.Reply) error {
	now := time.Now()
	r.CreatedAt = now
	r.UpdatedAt = now

	q := fmt.Sprintf(`INSERT INTO %s
		(ticket_id, body, author_type, author_id, is_internal, is_system, is_pinned, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, s.t("replies"))

	var err error
	r.ID, err = mailreceipt.Insert(ctx, s.db, r.TicketID, r.IsInternal, q,
		r.TicketID, r.Body, r.AuthorType, r.AuthorID,
		r.IsInternal, r.IsSystem, r.IsPinned, r.CreatedAt, r.UpdatedAt,
	)
	if err != nil {
		return err
	}

	uq := fmt.Sprintf("UPDATE %s SET updated_at = $1 WHERE id = $2", s.t("tickets"))
	_, _ = ticketaccess.ExecContext(ctx, s.db, uq, now, r.TicketID)
	return nil
}

func (s *PostgresStore) GetReply(ctx context.Context, id int64) (*models.Reply, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, body, author_type, author_id,
		is_internal, is_system, is_pinned, created_at, updated_at
		FROM %s WHERE id = $1`, s.t("replies"))

	r := &models.Reply{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&r.ID, &r.TicketID, &r.Body, &r.AuthorType, &r.AuthorID,
		&r.IsInternal, &r.IsSystem, &r.IsPinned, &r.CreatedAt, &r.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return r, err
}

func (s *PostgresStore) ListReplies(ctx context.Context, f models.ReplyFilters) ([]*models.Reply, error) {
	var where []string
	var args []any
	argN := 1

	where = append(where, fmt.Sprintf("ticket_id = $%d", argN))
	args = append(args, f.TicketID)
	argN++

	if f.Internal != nil {
		where = append(where, fmt.Sprintf("is_internal = $%d", argN))
		args = append(args, *f.Internal)
		argN++
	}
	if f.System != nil {
		where = append(where, fmt.Sprintf("is_system = $%d", argN))
		args = append(args, *f.System)
		argN++
	}
	if f.Pinned != nil {
		where = append(where, fmt.Sprintf("is_pinned = $%d", argN))
		args = append(args, *f.Pinned)
	}

	order := "ASC"
	if f.Descending {
		order = "DESC"
	}

	q := fmt.Sprintf(`SELECT id, ticket_id, body, author_type, author_id,
		is_internal, is_system, is_pinned, created_at, updated_at
		FROM %s WHERE %s ORDER BY created_at %s`,
		s.t("replies"), strings.Join(where, " AND "), order)

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var replies []*models.Reply
	for rows.Next() {
		r := &models.Reply{}
		if err := rows.Scan(
			&r.ID, &r.TicketID, &r.Body, &r.AuthorType, &r.AuthorID,
			&r.IsInternal, &r.IsSystem, &r.IsPinned, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		replies = append(replies, r)
	}
	return replies, rows.Err()
}

func (s *PostgresStore) UpdateReply(ctx context.Context, r *models.Reply) error {
	r.UpdatedAt = time.Now()
	q := fmt.Sprintf(`UPDATE %s SET body=$1, is_internal=$2, is_pinned=$3, updated_at=$4 WHERE id=$5`,
		s.t("replies"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, r.Body, r.IsInternal, r.IsPinned, r.UpdatedAt, r.ID)
	return err
}

func (s *PostgresStore) DeleteReply(ctx context.Context, id int64) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.t("replies"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

// --- Departments ---

func (s *PostgresStore) CreateDepartment(ctx context.Context, d *models.Department) error {
	now := time.Now()
	d.CreatedAt = now
	d.UpdatedAt = now

	q := fmt.Sprintf(`INSERT INTO %s (name, slug, description, email, is_active, default_sla_policy_id, created_at, updated_at, business_schedule_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`, s.t("departments"))

	return ticketaccess.QueryRowContext(ctx, s.db, q,
		d.Name, d.Slug, d.Description, d.Email, d.IsActive, d.DefaultSLAPolicyID, d.CreatedAt, d.UpdatedAt, d.BusinessScheduleID,
	).Scan(&d.ID)
}

func (s *PostgresStore) GetDepartment(ctx context.Context, id int64) (*models.Department, error) {
	q := fmt.Sprintf(`SELECT id, name, slug, description, email, is_active, default_sla_policy_id, created_at, updated_at, business_schedule_id
		FROM %s WHERE id = $1`, s.t("departments"))

	d := &models.Department{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&d.ID, &d.Name, &d.Slug, &d.Description, &d.Email, &d.IsActive, &d.DefaultSLAPolicyID, &d.CreatedAt, &d.UpdatedAt, &d.BusinessScheduleID,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

func (s *PostgresStore) ListDepartments(ctx context.Context, activeOnly bool) ([]*models.Department, error) {
	q := fmt.Sprintf(`SELECT id, name, slug, description, email, is_active, default_sla_policy_id, created_at, updated_at, business_schedule_id
		FROM %s`, s.t("departments"))
	if activeOnly {
		q += " WHERE is_active = TRUE"
	}
	q += " ORDER BY name"

	rows, err := ticketaccess.QueryContext(ctx, s.db, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var depts []*models.Department
	for rows.Next() {
		d := &models.Department{}
		if err := rows.Scan(
			&d.ID, &d.Name, &d.Slug, &d.Description, &d.Email, &d.IsActive, &d.DefaultSLAPolicyID, &d.CreatedAt, &d.UpdatedAt, &d.BusinessScheduleID,
		); err != nil {
			return nil, err
		}
		depts = append(depts, d)
	}
	return depts, rows.Err()
}

func (s *PostgresStore) UpdateDepartment(ctx context.Context, d *models.Department) error {
	d.UpdatedAt = time.Now()
	q := fmt.Sprintf(`UPDATE %s SET name=$1, slug=$2, description=$3, email=$4, is_active=$5,
		default_sla_policy_id=$6, updated_at=$7, business_schedule_id=$8 WHERE id=$9`, s.t("departments"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q,
		d.Name, d.Slug, d.Description, d.Email, d.IsActive, d.DefaultSLAPolicyID, d.UpdatedAt, d.BusinessScheduleID, d.ID,
	)
	return err
}

func (s *PostgresStore) DeleteDepartment(ctx context.Context, id int64) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.t("departments"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

// --- Tags ---

func (s *PostgresStore) CreateTag(ctx context.Context, t *models.Tag) error {
	now := time.Now()
	t.CreatedAt = now
	t.UpdatedAt = now

	q := fmt.Sprintf(`INSERT INTO %s (name, slug, color, description, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`, s.t("tags"))

	return ticketaccess.QueryRowContext(ctx, s.db, q,
		t.Name, t.Slug, t.Color, t.Description, t.CreatedAt, t.UpdatedAt,
	).Scan(&t.ID)
}

func (s *PostgresStore) GetTag(ctx context.Context, id int64) (*models.Tag, error) {
	q := fmt.Sprintf(`SELECT id, name, slug, color, description, created_at, updated_at
		FROM %s WHERE id = $1`, s.t("tags"))

	t := &models.Tag{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&t.ID, &t.Name, &t.Slug, &t.Color, &t.Description, &t.CreatedAt, &t.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

func (s *PostgresStore) ListTags(ctx context.Context) ([]*models.Tag, error) {
	q := fmt.Sprintf(`SELECT id, name, slug, color, description, created_at, updated_at
		FROM %s ORDER BY name`, s.t("tags"))

	rows, err := ticketaccess.QueryContext(ctx, s.db, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tags []*models.Tag
	for rows.Next() {
		t := &models.Tag{}
		if err := rows.Scan(
			&t.ID, &t.Name, &t.Slug, &t.Color, &t.Description, &t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	return tags, rows.Err()
}

func (s *PostgresStore) UpdateTag(ctx context.Context, t *models.Tag) error {
	t.UpdatedAt = time.Now()
	q := fmt.Sprintf(`UPDATE %s SET name=$1, slug=$2, color=$3, description=$4, updated_at=$5 WHERE id=$6`,
		s.t("tags"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, t.Name, t.Slug, t.Color, t.Description, t.UpdatedAt, t.ID)
	return err
}

func (s *PostgresStore) DeleteTag(ctx context.Context, id int64) error {
	// Remove join table entries first
	jq := fmt.Sprintf("DELETE FROM %s WHERE tag_id = $1", s.t("ticket_tags"))
	_, _ = ticketaccess.ExecContext(ctx, s.db, jq, id)

	q := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.t("tags"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

func (s *PostgresStore) AddTagToTicket(ctx context.Context, ticketID, tagID int64) error {
	q := fmt.Sprintf(`INSERT INTO %s (ticket_id, tag_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		s.t("ticket_tags"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, ticketID, tagID)
	return err
}

func (s *PostgresStore) RemoveTagFromTicket(ctx context.Context, ticketID, tagID int64) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE ticket_id = $1 AND tag_id = $2", s.t("ticket_tags"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, ticketID, tagID)
	return err
}

func (s *PostgresStore) GetTicketTags(ctx context.Context, ticketID int64) ([]*models.Tag, error) {
	q := fmt.Sprintf(`SELECT t.id, t.name, t.slug, t.color, t.description, t.created_at, t.updated_at
		FROM %s t INNER JOIN %s tt ON t.id = tt.tag_id
		WHERE tt.ticket_id = $1 ORDER BY t.name`, s.t("tags"), s.t("ticket_tags"))

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tags []*models.Tag
	for rows.Next() {
		t := &models.Tag{}
		if err := rows.Scan(
			&t.ID, &t.Name, &t.Slug, &t.Color, &t.Description, &t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	return tags, rows.Err()
}

// --- SLA Policies ---

func (s *PostgresStore) CreateSLAPolicy(ctx context.Context, p *models.SLAPolicy) error {
	now := time.Now()
	p.CreatedAt = now
	p.UpdatedAt = now

	q := fmt.Sprintf(`INSERT INTO %s
		(name, description, first_response_hours, resolution_hours, is_active, is_default, created_at, updated_at, department_id, ticket_type, business_hours_only, business_schedule_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id`, s.t("sla_policies"))

	return ticketaccess.QueryRowContext(ctx, s.db, q,
		p.Name, p.Description, p.FirstResponseHours, p.ResolutionHours,
		p.IsActive, p.IsDefault, p.CreatedAt, p.UpdatedAt, p.DepartmentID, p.TicketType, p.BusinessHoursOnly, p.BusinessScheduleID,
	).Scan(&p.ID)
}

func (s *PostgresStore) GetSLAPolicy(ctx context.Context, id int64) (*models.SLAPolicy, error) {
	q := fmt.Sprintf(`SELECT id, name, description, first_response_hours, resolution_hours,
		is_active, is_default, created_at, updated_at, department_id, ticket_type, business_hours_only, business_schedule_id
		FROM %s WHERE id = $1`, s.t("sla_policies"))

	p := &models.SLAPolicy{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&p.ID, &p.Name, &p.Description, &p.FirstResponseHours, &p.ResolutionHours,
		&p.IsActive, &p.IsDefault, &p.CreatedAt, &p.UpdatedAt, &p.DepartmentID, &p.TicketType, &p.BusinessHoursOnly, &p.BusinessScheduleID,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

func (s *PostgresStore) GetDefaultSLAPolicy(ctx context.Context) (*models.SLAPolicy, error) {
	q := fmt.Sprintf(`SELECT id, name, description, first_response_hours, resolution_hours,
		is_active, is_default, created_at, updated_at, department_id, ticket_type, business_hours_only, business_schedule_id
		FROM %s WHERE is_default = TRUE AND is_active = TRUE AND department_id IS NULL AND ticket_type IS NULL ORDER BY id LIMIT 1`, s.t("sla_policies"))

	p := &models.SLAPolicy{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q).Scan(
		&p.ID, &p.Name, &p.Description, &p.FirstResponseHours, &p.ResolutionHours,
		&p.IsActive, &p.IsDefault, &p.CreatedAt, &p.UpdatedAt, &p.DepartmentID, &p.TicketType, &p.BusinessHoursOnly, &p.BusinessScheduleID,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

func (s *PostgresStore) ListSLAPolicies(ctx context.Context, activeOnly bool) ([]*models.SLAPolicy, error) {
	q := fmt.Sprintf(`SELECT id, name, description, first_response_hours, resolution_hours,
		is_active, is_default, created_at, updated_at, department_id, ticket_type, business_hours_only, business_schedule_id
		FROM %s`, s.t("sla_policies"))
	if activeOnly {
		q += " WHERE is_active = TRUE"
	}
	q += " ORDER BY name"

	rows, err := ticketaccess.QueryContext(ctx, s.db, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var policies []*models.SLAPolicy
	for rows.Next() {
		p := &models.SLAPolicy{}
		if err := rows.Scan(
			&p.ID, &p.Name, &p.Description, &p.FirstResponseHours, &p.ResolutionHours,
			&p.IsActive, &p.IsDefault, &p.CreatedAt, &p.UpdatedAt, &p.DepartmentID, &p.TicketType, &p.BusinessHoursOnly, &p.BusinessScheduleID,
		); err != nil {
			return nil, err
		}
		policies = append(policies, p)
	}
	return policies, rows.Err()
}

func (s *PostgresStore) UpdateSLAPolicy(ctx context.Context, p *models.SLAPolicy) error {
	p.UpdatedAt = time.Now()
	q := fmt.Sprintf(`UPDATE %s SET name=$1, description=$2, first_response_hours=$3,
		resolution_hours=$4, is_active=$5, is_default=$6, updated_at=$7, department_id=$8, ticket_type=$9, business_hours_only=$10, business_schedule_id=$11 WHERE id=$12`,
		s.t("sla_policies"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q,
		p.Name, p.Description, p.FirstResponseHours, p.ResolutionHours,
		p.IsActive, p.IsDefault, p.UpdatedAt, p.DepartmentID, p.TicketType, p.BusinessHoursOnly, p.BusinessScheduleID, p.ID,
	)
	return err
}

func (s *PostgresStore) DeleteSLAPolicy(ctx context.Context, id int64) error {
	q := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.t("sla_policies"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

// --- Activities ---

func (s *PostgresStore) CreateActivity(ctx context.Context, a *models.Activity) error {
	a.CreatedAt = time.Now()
	q := fmt.Sprintf(`INSERT INTO %s (ticket_id, action, causer_type, causer_id, details, created_at)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`, s.t("ticket_activities"))

	return ticketaccess.QueryRowContext(ctx, s.db, q,
		a.TicketID, a.Action, a.CauserType, a.CauserID, a.Details, a.CreatedAt,
	).Scan(&a.ID)
}

func (s *PostgresStore) ListActivities(ctx context.Context, ticketID int64, limit int) ([]*models.Activity, error) {
	if limit <= 0 {
		limit = 20
	}
	q := fmt.Sprintf(`SELECT id, ticket_id, action, causer_type, causer_id, details, created_at
		FROM %s WHERE ticket_id = $1 ORDER BY created_at DESC LIMIT %d`,
		s.t("ticket_activities"), limit)

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var activities []*models.Activity
	for rows.Next() {
		a := &models.Activity{}
		if err := rows.Scan(
			&a.ID, &a.TicketID, &a.Action, &a.CauserType, &a.CauserID, &a.Details, &a.CreatedAt,
		); err != nil {
			return nil, err
		}
		activities = append(activities, a)
	}
	return activities, rows.Err()
}

// --- Snooze ---

func (s *PostgresStore) ListSnoozedDueBefore(ctx context.Context, before time.Time) ([]*models.Ticket, error) {
	q := fmt.Sprintf(`SELECT id, reference, subject, description, status, priority, ticket_type, account_type, account_id,
		requester_type, requester_id, guest_name, guest_email, guest_token, contact_id,
		assigned_to, department_id, sla_policy_id, merged_into_id,
		sla_first_response_due_at, sla_resolution_due_at, sla_breached,
		first_response_at, resolved_at, closed_at, metadata, created_at, updated_at, ticket_status_id,
		snoozed_until, snoozed_by, status_before_snooze
		FROM %s WHERE status = $1 AND snoozed_until IS NOT NULL AND snoozed_until <= $2`,
		s.t("tickets"))

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, models.StatusSnoozed, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tickets []*models.Ticket
	for rows.Next() {
		t := &models.Ticket{}
		if err := rows.Scan(
			&t.ID, &t.Reference, &t.Subject, &t.Description, &t.Status, &t.Priority, &t.TicketType, &t.AccountType, &t.AccountID,
			&t.RequesterType, &t.RequesterID, &t.GuestName, &t.GuestEmail, &t.GuestToken, &t.ContactID,
			&t.AssignedTo, &t.DepartmentID, &t.SLAPolicyID, &t.MergedIntoID,
			&t.SLAFirstResponseDueAt, &t.SLAResolutionDueAt, &t.SLABreached,
			&t.FirstResponseAt, &t.ResolvedAt, &t.ClosedAt, &t.Metadata, &t.CreatedAt, &t.UpdatedAt, &t.TicketStatusID,
			&t.SnoozedUntil, &t.SnoozedBy, &t.StatusBeforeSnooze,
		); err != nil {
			return nil, err
		}
		tickets = append(tickets, t)
	}
	return tickets, rows.Err()
}

// --- Saved Views ---

func (s *PostgresStore) CreateSavedView(ctx context.Context, sv *models.SavedView) error {
	q := fmt.Sprintf(`INSERT INTO %s (name, filters, user_id, is_shared, is_default, position, icon, color, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`, s.t("saved_views"))
	now := time.Now()
	sv.CreatedAt = now
	sv.UpdatedAt = now
	return ticketaccess.QueryRowContext(ctx, s.db, q,
		sv.Name, sv.Filters, sv.UserID, sv.IsShared, sv.IsDefault, sv.Position, sv.Icon, sv.Color, sv.CreatedAt, sv.UpdatedAt,
	).Scan(&sv.ID)
}

func (s *PostgresStore) GetSavedView(ctx context.Context, id int64) (*models.SavedView, error) {
	q := fmt.Sprintf(`SELECT id, name, filters, user_id, is_shared, is_default, position, icon, color, created_at, updated_at
		FROM %s WHERE id = $1`, s.t("saved_views"))
	sv := &models.SavedView{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&sv.ID, &sv.Name, &sv.Filters, &sv.UserID, &sv.IsShared, &sv.IsDefault, &sv.Position, &sv.Icon, &sv.Color, &sv.CreatedAt, &sv.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return sv, nil
}

func (s *PostgresStore) ListSavedViews(ctx context.Context, userID models.UserID, includeShared bool) ([]*models.SavedView, error) {
	var q string
	var args []any
	if includeShared {
		q = fmt.Sprintf(`SELECT id, name, filters, user_id, is_shared, is_default, position, icon, color, created_at, updated_at
			FROM %s WHERE user_id = $1 OR is_shared = TRUE ORDER BY position ASC, id ASC`, s.t("saved_views"))
		args = []any{userID}
	} else {
		q = fmt.Sprintf(`SELECT id, name, filters, user_id, is_shared, is_default, position, icon, color, created_at, updated_at
			FROM %s WHERE user_id = $1 ORDER BY position ASC, id ASC`, s.t("saved_views"))
		args = []any{userID}
	}
	rows, err := ticketaccess.QueryContext(ctx, s.db, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var views []*models.SavedView
	for rows.Next() {
		sv := &models.SavedView{}
		if err := rows.Scan(&sv.ID, &sv.Name, &sv.Filters, &sv.UserID, &sv.IsShared, &sv.IsDefault, &sv.Position, &sv.Icon, &sv.Color, &sv.CreatedAt, &sv.UpdatedAt); err != nil {
			return nil, err
		}
		views = append(views, sv)
	}
	return views, rows.Err()
}

func (s *PostgresStore) UpdateSavedView(ctx context.Context, sv *models.SavedView) error {
	sv.UpdatedAt = time.Now()
	q := fmt.Sprintf(`UPDATE %s SET name=$1, filters=$2, is_shared=$3, is_default=$4, position=$5, icon=$6, color=$7, updated_at=$8 WHERE id=$9`, s.t("saved_views"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, sv.Name, sv.Filters, sv.IsShared, sv.IsDefault, sv.Position, sv.Icon, sv.Color, sv.UpdatedAt, sv.ID)
	return err
}

func (s *PostgresStore) DeleteSavedView(ctx context.Context, id int64) error {
	q := fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, s.t("saved_views"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

func (s *PostgresStore) ReorderSavedViews(ctx context.Context, userID models.UserID, ids []int64) error {
	for i, id := range ids {
		q := fmt.Sprintf(`UPDATE %s SET position = $1 WHERE id = $2 AND (user_id = $3 OR is_shared = TRUE)`, s.t("saved_views"))
		if _, err := ticketaccess.ExecContext(ctx, s.db, q, i, id, userID); err != nil {
			return err
		}
	}
	return nil
}

// --- Attachments ---

func (s *PostgresStore) CreateAttachment(ctx context.Context, a *models.Attachment) error {
	now := time.Now()
	a.CreatedAt = now

	q := fmt.Sprintf(`INSERT INTO %s
		(ticket_id, reply_id, original_filename, mime_type, size, storage_path, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`, s.t("attachments"))

	return ticketaccess.QueryRowContext(ctx, s.db, q,
		a.TicketID, a.ReplyID, a.OriginalFilename, a.MimeType, a.Size, a.StoragePath, a.CreatedAt,
	).Scan(&a.ID)
}

func (s *PostgresStore) GetAttachmentByID(ctx context.Context, id int64) (*models.Attachment, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, reply_id, original_filename, mime_type, size, storage_path, created_at
		FROM %s WHERE id = $1`, s.t("attachments"))

	a := &models.Attachment{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&a.ID, &a.TicketID, &a.ReplyID, &a.OriginalFilename, &a.MimeType, &a.Size, &a.StoragePath, &a.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return a, err
}

func (s *PostgresStore) GetAttachmentsByTicketID(ctx context.Context, ticketID int64) ([]*models.Attachment, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, reply_id, original_filename, mime_type, size, storage_path, created_at
		FROM %s WHERE ticket_id = $1 ORDER BY created_at ASC`, s.t("attachments"))

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var attachments []*models.Attachment
	for rows.Next() {
		a := &models.Attachment{}
		if err := rows.Scan(
			&a.ID, &a.TicketID, &a.ReplyID, &a.OriginalFilename, &a.MimeType, &a.Size, &a.StoragePath, &a.CreatedAt,
		); err != nil {
			return nil, err
		}
		attachments = append(attachments, a)
	}
	return attachments, rows.Err()
}

func (s *PostgresStore) GetAttachmentsByReplyID(ctx context.Context, replyID int64) ([]*models.Attachment, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, reply_id, original_filename, mime_type, size, storage_path, created_at
		FROM %s WHERE reply_id = $1 ORDER BY created_at ASC`, s.t("attachments"))

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, replyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var attachments []*models.Attachment
	for rows.Next() {
		a := &models.Attachment{}
		if err := rows.Scan(
			&a.ID, &a.TicketID, &a.ReplyID, &a.OriginalFilename, &a.MimeType, &a.Size, &a.StoragePath, &a.CreatedAt,
		); err != nil {
			return nil, err
		}
		attachments = append(attachments, a)
	}
	return attachments, rows.Err()
}

// --- Contacts (Pattern B public-ticket dedupe) ---

func (s *PostgresStore) GetContactByEmail(ctx context.Context, normalizedEmail string) (*models.Contact, error) {
	q := fmt.Sprintf(`SELECT id, email, name, user_id, metadata, created_at, updated_at
		FROM %s WHERE email = $1`, s.t("contacts"))

	c := &models.Contact{}
	var metadataRaw sql.NullString
	err := ticketaccess.QueryRowContext(ctx, s.db, q, normalizedEmail).Scan(
		&c.ID, &c.Email, &c.Name, &c.UserID, &metadataRaw, &c.CreatedAt, &c.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if metadataRaw.Valid && metadataRaw.String != "" {
		_ = json.Unmarshal([]byte(metadataRaw.String), &c.Metadata)
	}
	return c, nil
}

func (s *PostgresStore) CreateContact(ctx context.Context, c *models.Contact) error {
	now := time.Now()
	c.CreatedAt = now
	c.UpdatedAt = now
	metadata := "{}"
	if c.Metadata != nil {
		b, err := json.Marshal(c.Metadata)
		if err == nil {
			metadata = string(b)
		}
	}
	q := fmt.Sprintf(`INSERT INTO %s (email, name, user_id, metadata, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`, s.t("contacts"))
	return ticketaccess.QueryRowContext(ctx, s.db, q, c.Email, c.Name, c.UserID, metadata, c.CreatedAt, c.UpdatedAt).Scan(&c.ID)
}

func (s *PostgresStore) UpdateContactName(ctx context.Context, id int64, name string) error {
	q := fmt.Sprintf(`UPDATE %s SET name = $1, updated_at = $2 WHERE id = $3`, s.t("contacts"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, name, time.Now(), id)
	return err
}

// GetSetting returns the stored value for the given key, or "" with nil
// error when the key is missing. Callers can use the empty-string
// return to apply a default without checking a boolean.
func (s *PostgresStore) GetSetting(ctx context.Context, key string) (string, error) {
	q := fmt.Sprintf("SELECT value FROM %s WHERE key = $1", s.t("settings"))
	var value sql.NullString
	err := ticketaccess.QueryRowContext(ctx, s.db, q, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !value.Valid {
		return "", nil
	}
	return value.String, nil
}

// --- Ticket subjects ---

func scanTicketSubjectLink(row interface {
	Scan(dest ...any) error
}) (*models.TicketSubjectLink, error) {
	l := &models.TicketSubjectLink{}
	err := row.Scan(
		&l.ID, &l.TicketID, &l.SubjectType, &l.SubjectID, &l.Role, &l.Position,
		&l.CreatedAt, &l.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return l, err
}

const ticketSubjectLinkCols = `id, ticket_id, subject_type, subject_id, role, position, created_at, updated_at`

func (s *PostgresStore) ListTicketSubjectLinks(ctx context.Context, ticketID int64) ([]*models.TicketSubjectLink, error) {
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE ticket_id = $1 ORDER BY position, id`,
		ticketSubjectLinkCols, s.t("ticket_subjects"))
	rows, err := ticketaccess.QueryContext(ctx, s.db, q, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var links []*models.TicketSubjectLink
	for rows.Next() {
		l := &models.TicketSubjectLink{}
		if err := rows.Scan(
			&l.ID, &l.TicketID, &l.SubjectType, &l.SubjectID, &l.Role, &l.Position,
			&l.CreatedAt, &l.UpdatedAt,
		); err != nil {
			return nil, err
		}
		links = append(links, l)
	}
	return links, rows.Err()
}

func (s *PostgresStore) GetTicketSubjectLink(ctx context.Context, id int64) (*models.TicketSubjectLink, error) {
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE id = $1`, ticketSubjectLinkCols, s.t("ticket_subjects"))
	row := ticketaccess.QueryRowContext(ctx, s.db, q, id)
	return scanTicketSubjectLink(row)
}

func (s *PostgresStore) UpsertTicketSubjectLink(ctx context.Context, link *models.TicketSubjectLink) error {
	now := time.Now()
	if link.CreatedAt.IsZero() {
		link.CreatedAt = now
	}
	link.UpdatedAt = now

	q := fmt.Sprintf(`INSERT INTO %s
		(ticket_id, subject_type, subject_id, role, position, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (ticket_id, subject_type, subject_id)
		DO UPDATE SET role = EXCLUDED.role, position = EXCLUDED.position, updated_at = EXCLUDED.updated_at
		RETURNING %s`, s.t("ticket_subjects"), ticketSubjectLinkCols)

	return ticketaccess.QueryRowContext(ctx, s.db, q,
		link.TicketID, link.SubjectType, link.SubjectID, link.Role, link.Position,
		link.CreatedAt, link.UpdatedAt,
	).Scan(
		&link.ID, &link.TicketID, &link.SubjectType, &link.SubjectID, &link.Role, &link.Position,
		&link.CreatedAt, &link.UpdatedAt,
	)
}

func (s *PostgresStore) DeleteTicketSubjectLink(ctx context.Context, id int64) error {
	q := fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, s.t("ticket_subjects"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

func (s *PostgresStore) DeleteTicketSubjectLinksByTicket(ctx context.Context, ticketID int64) error {
	q := fmt.Sprintf(`DELETE FROM %s WHERE ticket_id = $1`, s.t("ticket_subjects"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, ticketID)
	return err
}

func (s *PostgresStore) MaxTicketSubjectPosition(ctx context.Context, ticketID int64) (int, error) {
	q := fmt.Sprintf(`SELECT COALESCE(MAX(position), -1) FROM %s WHERE ticket_id = $1`, s.t("ticket_subjects"))
	var max int
	err := ticketaccess.QueryRowContext(ctx, s.db, q, ticketID).Scan(&max)
	return max, err
}

// SetSetting upserts the key/value pair. Uses INSERT ... ON CONFLICT (key)
// DO UPDATE for atomicity; relies on the unique index on key.
func (s *PostgresStore) SetSetting(ctx context.Context, key, value string) error {
	q := fmt.Sprintf(`INSERT INTO %s (key, value, created_at, updated_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = CURRENT_TIMESTAMP`,
		s.t("settings"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, key, value)
	return err
}

func (s *PostgresStore) ConfigureTicketAccess(access *ticketaccess.Access) { s.access = access }
func (s *PostgresStore) TicketAccess() *ticketaccess.Access                { return s.access }
