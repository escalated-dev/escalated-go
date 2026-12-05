package migrations_test

import (
	"testing"

	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/migrations"
)

func migrateWith(t *testing.T, prefix string, opts migrations.Options) {
	t.Helper()
	db := testdb.Open(t)
	var err error
	if testdb.Driver(t) == "sqlite" {
		err = migrations.MigrateSQLiteWith(db, prefix, opts)
	} else {
		err = migrations.MigrateWith(db, prefix, opts)
	}
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, c := range []struct{ table, column string }{
		{"tickets", "assigned_to"},
		{"tickets", "snoozed_by"}, // added by the upgrade step
		{"role_user", "user_id"},
		{"import_jobs", "user_id"},
		{"chat_sessions", "agent_id"},
	} {
		if !testdb.IsTextColumn(t, db, prefix+c.table, c.column) {
			t.Errorf("%s%s.%s is not a string column", prefix, c.table, c.column)
		}
	}
}

// The user key type can be given to the migrations directly, without the
// process environment.
func TestTheUserKeyTypeCanBeAnOption(t *testing.T) {
	t.Setenv(migrations.EnvUserKeyType, "")
	migrateWith(t, "ukopt_", migrations.Options{UserKeyType: "uuid"})
}

// An empty UserKeyType reads ESCALATED_USER_KEY_TYPE through Getenv.
func TestTheUserKeyTypeIsReadThroughGetenv(t *testing.T) {
	t.Setenv(migrations.EnvUserKeyType, "")
	migrateWith(t, "ukenv_", migrations.Options{Getenv: func(key string) string {
		if key == migrations.EnvUserKeyType {
			return "string"
		}
		return ""
	}})
}

func TestUserIDColumnTypeFor(t *testing.T) {
	for keyType, want := range map[string]string{
		"": "BIGINT", "int": "BIGINT", "bigint": "BIGINT",
		"uuid": "VARCHAR(255)", " UUID ": "VARCHAR(255)", "string": "VARCHAR(255)", "varchar": "VARCHAR(255)",
	} {
		if got := migrations.UserIDColumnTypeFor(keyType); got != want {
			t.Errorf("UserIDColumnTypeFor(%q) = %q, want %q", keyType, got, want)
		}
	}
}
