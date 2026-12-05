package escalated

import (
	"fmt"

	"github.com/escalated-dev/escalated-go/migrations"
)

// Migrate creates or upgrades Escalated's tables on cfg.DB, as
// migrations.Migrate (PostgreSQL) or migrations.MigrateSQLite would, for
// cfg.DatabaseDialect (detected from cfg.DB when empty) and cfg.TablePrefix
// ("escalated_" when empty). The host user id columns follow
// cfg.UserKeyType, else ESCALATED_USER_KEY_TYPE read through cfg.Getenv. It
// is idempotent: run it on every start or after each upgrade.
func Migrate(cfg Config) error {
	if cfg.DB == nil {
		return fmt.Errorf("escalated: Config.DB is required")
	}
	prefix := cfg.TablePrefix
	if prefix == "" {
		prefix = "escalated_"
	}
	dialect := cfg.DatabaseDialect
	if dialect == "" {
		detected, err := DetectDialect(cfg.DB)
		if err != nil {
			return err
		}
		dialect = detected
	}
	opts := migrations.Options{UserKeyType: cfg.UserKeyType, Getenv: cfg.Getenv}
	switch dialect {
	case DialectSQLite:
		return migrations.MigrateSQLiteWith(cfg.DB, prefix, opts)
	case DialectPostgres:
		return migrations.MigrateWith(cfg.DB, prefix, opts)
	}
	return fmt.Errorf("escalated: unsupported Config.DatabaseDialect %q; use %q or %q", dialect, DialectPostgres, DialectSQLite)
}
