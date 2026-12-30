// Package migrations provides embedded SQL migrations for the Escalated ticket system.
// Call Migrate(db, prefix) to create all required tables.
package migrations

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
)

// EnvUserKeyType is the environment variable an empty Options.UserKeyType
// reads.
const EnvUserKeyType = "ESCALATED_USER_KEY_TYPE"

// Options configure MigrateWith and MigrateSQLiteWith.
type Options struct {
	// UserKeyType is the kind of key the host's users have: "uuid",
	// "string" or "varchar" create every host user id column as
	// VARCHAR(255); "int", "bigint" or anything else as BIGINT. Empty reads
	// ESCALATED_USER_KEY_TYPE through Getenv.
	UserKeyType string

	// Getenv reads ESCALATED_USER_KEY_TYPE when UserKeyType is empty. Nil is
	// os.Getenv.
	Getenv func(key string) string
}

// userIDColumnType is the column type for a host user id under o.
func (o Options) userIDColumnType() string {
	keyType := o.UserKeyType
	if strings.TrimSpace(keyType) == "" {
		getenv := o.Getenv
		if getenv == nil {
			getenv = os.Getenv
		}
		keyType = getenv(EnvUserKeyType)
	}
	return UserIDColumnTypeFor(keyType)
}

// UserIDColumnType returns the SQL column type for a host user id.
// Default BIGINT (existing behavior). Set ESCALATED_USER_KEY_TYPE=uuid|string
// (or varchar) to use VARCHAR(255) for UUID/string-keyed hosts.
func UserIDColumnType() string {
	return Options{}.userIDColumnType()
}

// UserIDColumnTypeFor returns the SQL column type for a host user id of the
// given key type: VARCHAR(255) for "uuid", "string" or "varchar" (any case),
// BIGINT otherwise.
func UserIDColumnTypeFor(keyType string) string {
	switch strings.ToLower(strings.TrimSpace(keyType)) {
	case "uuid", "string", "varchar":
		return "VARCHAR(255)"
	default:
		return "BIGINT"
	}
}

// Migrate runs all Escalated migrations against the given database.
// It is idempotent — tables are created with IF NOT EXISTS.
// The prefix is prepended to all table names (e.g., "escalated_").
// Migrate creates the schema on PostgreSQL.
//
// Timestamp columns are TIMESTAMPTZ. A bare TIMESTAMP has no time zone, so the
// driver writes the local wall clock and reads it back labelled UTC -- every
// instant shifted by the server's offset, which showed up as a retry scheduled
// a minute ahead coming back hours in the past. These columns all mean an
// instant, and TIMESTAMPTZ is the type that stores one.
//
// The host user id columns follow ESCALATED_USER_KEY_TYPE; MigrateWith takes
// it as an option instead.
func Migrate(db *sql.DB, prefix string) error {
	return MigrateWith(db, prefix, Options{})
}

// MigrateWith is Migrate with options: the host user key type without the
// process environment.
func MigrateWith(db *sql.DB, prefix string, opts Options) error {
	userCol := opts.userIDColumnType()
	stmts := append(migrationStatements(prefix, userCol), postgresUpgradeStatements(prefix)...)
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migration error: %w\nSQL: %s", err, stmt)
		}
	}
	return upgradeTicketAccess(db, prefix, true, userCol)
}

// postgresUpgradeStatements bring an existing PostgreSQL schema forward where a
// shipped CREATE TABLE declared a column with the wrong type. Migrate runs on
// every start, and CREATE TABLE IF NOT EXISTS never touches a table that is
// already there, so a correction has to be a statement of its own, written to
// do nothing once it has been applied. They run after the CREATE TABLEs, so a
// fresh install takes the same path as an upgraded one.
//
// SQLite needs none of these: it has no boolean type to disagree with, and
// MigrateSQLite does not run them.
func postgresUpgradeStatements(p string) []string {
	return []string{
		// escalation_rules.is_active shipped as INTEGER NOT NULL DEFAULT 1. Every
		// other is_active column is BOOLEAN and the handlers bind a Go bool, which
		// PostgreSQL refuses for an integer column, so a rule could be neither
		// created nor switched on or off. Stored values carry over: 0 becomes
		// false and anything else true.
		fmt.Sprintf(`DO $$
BEGIN
	IF EXISTS (
		SELECT 1 FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name = '%[1]s'
		   AND column_name = 'is_active'
		   AND data_type = 'integer'
	) THEN
		ALTER TABLE %[1]s ALTER COLUMN is_active DROP DEFAULT;
		ALTER TABLE %[1]s ALTER COLUMN is_active TYPE BOOLEAN USING is_active <> 0;
		ALTER TABLE %[1]s ALTER COLUMN is_active SET DEFAULT TRUE;
	END IF;
END
$$`, p+"escalation_rules"),
	}
}

func migrationStatements(p, userCol string) []string {
	// Use TEXT for JSON columns — works on both PostgreSQL (json/jsonb also accepts TEXT) and SQLite.
	// PostgreSQL users can alter these to jsonb after migration if desired.
	stmts := []string{
		// 1. SLA Policies (created first because departments reference them)
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			description TEXT,
			first_response_hours TEXT NOT NULL,
			resolution_hours TEXT NOT NULL,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			is_default BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"sla_policies"),

		// 2. Departments
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			description TEXT,
			email VARCHAR(255),
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			default_sla_policy_id BIGINT REFERENCES %s(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"departments", p+"sla_policies"),

		// 3. Tags
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			color VARCHAR(7),
			description TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"tags"),

		// 4. Tickets
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			reference VARCHAR(255) NOT NULL,
			subject VARCHAR(255) NOT NULL,
			description TEXT NOT NULL,
			status INTEGER NOT NULL DEFAULT 0,
			priority INTEGER NOT NULL DEFAULT 1,
			ticket_type VARCHAR(50) DEFAULT 'question',
			requester_type VARCHAR(255),
			requester_id %s,
			guest_name VARCHAR(255),
			guest_email VARCHAR(255),
			guest_token VARCHAR(64),
			contact_id BIGINT,
			assigned_to %s,
			department_id BIGINT REFERENCES %s(id) ON DELETE SET NULL,
			sla_policy_id BIGINT REFERENCES %s(id) ON DELETE SET NULL,
			merged_into_id BIGINT,
			sla_first_response_due_at TIMESTAMPTZ,
			sla_resolution_due_at TIMESTAMPTZ,
			sla_breached BOOLEAN NOT NULL DEFAULT FALSE,
			first_response_at TIMESTAMPTZ,
			resolved_at TIMESTAMPTZ,
			closed_at TIMESTAMPTZ,
			metadata TEXT DEFAULT '{}',
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"tickets", userCol, userCol, p+"departments", p+"sla_policies"),

		// 5. Replies
		//
		// The arguments used to be (replies, userCol, tickets), which put the
		// user-key type where the tickets table belongs and the tickets table
		// where the user-key type belongs -- `REFERENCES BIGINT(id)` and
		// `author_id escalated_tickets`. PostgreSQL refuses that outright.
		// Nothing had ever run these migrations, so nothing had ever said so.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			body TEXT NOT NULL,
			author_type VARCHAR(255),
			author_id %s,
			is_internal BOOLEAN NOT NULL DEFAULT FALSE,
			is_system BOOLEAN NOT NULL DEFAULT FALSE,
			is_pinned BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"replies", p+"tickets", userCol),

		// 6. Ticket tags join table
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			ticket_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			tag_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			PRIMARY KEY (ticket_id, tag_id)
		)`, p+"ticket_tags", p+"tickets", p+"tags"),

		// 6a. Ticket followers join table — host users who follow a ticket and
		// are a notification target alongside the assignee/requester. See #72.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			ticket_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			user_id %s NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (ticket_id, user_id)
		)`, p+"ticket_followers", p+"tickets", userCol),

		// 6b. Ticket subjects — host entities a ticket is about (polymorphic).
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			subject_type VARCHAR(255) NOT NULL,
			subject_id VARCHAR(255) NOT NULL,
			role VARCHAR(255),
			position INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (ticket_id, subject_type, subject_id)
		)`, p+"ticket_subjects", p+"tickets"),

		// 7. Ticket activities
		//
		// Same swap as replies above: the arguments were (ticket_activities,
		// userCol, tickets), so the statement asked for `REFERENCES BIGINT(id)`
		// and `causer_id escalated_tickets`.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			action VARCHAR(255) NOT NULL,
			causer_type VARCHAR(255),
			causer_id %s,
			details TEXT DEFAULT '{}',
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"ticket_activities", p+"tickets", userCol),

		// 8. Email Channels
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			email_address VARCHAR(255) NOT NULL,
			display_name VARCHAR(255),
			department_id BIGINT REFERENCES %s(id) ON DELETE SET NULL,
			is_default BOOLEAN NOT NULL DEFAULT FALSE,
			is_verified BOOLEAN NOT NULL DEFAULT FALSE,
			dkim_status VARCHAR(32) NOT NULL DEFAULT 'pending',
			dkim_public_key TEXT,
			dkim_selector VARCHAR(255),
			reply_to_address VARCHAR(255),
			smtp_protocol VARCHAR(32) DEFAULT 'tls',
			smtp_host VARCHAR(255),
			smtp_port INTEGER,
			smtp_username VARCHAR(255),
			smtp_password VARCHAR(255),
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"email_channels", p+"departments"),

		// 9. Custom Fields
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			field_type VARCHAR(50) NOT NULL DEFAULT 'text',
			description TEXT,
			is_required BOOLEAN NOT NULL DEFAULT FALSE,
			options TEXT,
			default_value VARCHAR(255),
			entity_type VARCHAR(50) NOT NULL DEFAULT 'ticket',
			position INTEGER NOT NULL DEFAULT 0,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"custom_fields"),

		// 10. Custom Field Values
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			custom_field_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			entity_type VARCHAR(50) NOT NULL DEFAULT 'ticket',
			entity_id BIGINT NOT NULL,
			value TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"custom_field_values", p+"custom_fields"),

		// 11. Custom Objects
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			description TEXT,
			field_definitions TEXT DEFAULT '{}',
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"custom_objects"),

		// 12. Custom Object Records
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			custom_object_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			title VARCHAR(255),
			data TEXT DEFAULT '{}',
			linked_entity_type VARCHAR(50),
			linked_entity_id BIGINT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"custom_object_records", p+"custom_objects"),

		// 13. Audit Logs
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			action VARCHAR(255) NOT NULL,
			entity_type VARCHAR(50) NOT NULL,
			entity_id BIGINT,
			performer_type VARCHAR(50),
			performer_id %s,
			old_values TEXT,
			new_values TEXT,
			ip_address VARCHAR(45),
			user_agent VARCHAR(255),
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"audit_logs", userCol),

		// 14. Business Schedules
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			timezone VARCHAR(64) NOT NULL DEFAULT 'UTC',
			hours TEXT NOT NULL DEFAULT '{}',
			is_default BOOLEAN NOT NULL DEFAULT FALSE,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"business_schedules"),

		// 15. Holidays
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			business_schedule_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			name VARCHAR(255) NOT NULL,
			date DATE NOT NULL,
			is_recurring BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"holidays", p+"business_schedules"),

		// 16. Two Factors
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			user_id %s NOT NULL,
			method VARCHAR(32) NOT NULL DEFAULT 'totp',
			secret VARCHAR(255),
			recovery_codes TEXT,
			is_enabled BOOLEAN NOT NULL DEFAULT FALSE,
			verified_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"two_factors", userCol),

		// 17. Workflows
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			description TEXT,
			trigger_event VARCHAR(255) NOT NULL,
			conditions TEXT NOT NULL DEFAULT '{}',
			actions TEXT NOT NULL DEFAULT '[]',
			position INTEGER NOT NULL DEFAULT 0,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			stop_on_match BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"workflows"),

		// 18. Workflow Logs
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			workflow_id BIGINT NOT NULL,
			ticket_id BIGINT NOT NULL,
			trigger_event VARCHAR(255) NOT NULL,
			status VARCHAR(32) NOT NULL,
			actions_executed TEXT DEFAULT '[]',
			error_message TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"workflow_logs"),

		// 19. Delayed Actions
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			workflow_id BIGINT NOT NULL,
			ticket_id BIGINT NOT NULL,
			action_data TEXT NOT NULL DEFAULT '{}',
			execute_at TIMESTAMPTZ NOT NULL,
			executed BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"delayed_actions"),

		// 20. Attachments
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			reply_id BIGINT REFERENCES %s(id) ON DELETE SET NULL,
			original_filename VARCHAR(255) NOT NULL,
			mime_type VARCHAR(255) NOT NULL,
			size BIGINT NOT NULL DEFAULT 0,
			storage_path TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"attachments", p+"tickets", p+"replies"),

		// 21. Contacts (Pattern B — first-class identity for guest
		// requesters, deduped by email). See escalated-dev/escalated
		// docs/superpowers/plans/2026-04-24-public-tickets-rollout-status.md
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			email VARCHAR(320) NOT NULL UNIQUE,
			name VARCHAR(255),
			user_id %s,
			metadata TEXT NOT NULL DEFAULT '{}',
			marketing_opt_out_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"contacts", userCol),

		// NOTE: contact_id is already included in the tickets
		// CREATE TABLE above. Deployments that ran prior migrations
		// before this commit must manually add the column:
		//
		//     Postgres: ALTER TABLE escalated_tickets ADD COLUMN
		//               IF NOT EXISTS contact_id BIGINT;
		//     SQLite:   ALTER TABLE escalated_tickets ADD COLUMN
		//               contact_id INTEGER;  (pre-check column existence)
		//
		// The repo convention is fresh-install only; an operator-run
		// ALTER is intentional rather than baking a cross-dialect
		// IF-NOT-EXISTS into the migration runner.

		// 22. Settings — key/value runtime configuration. Backs the
		// public-ticket guest policy (mode / user_id / signup URL
		// template) plus any future runtime-switchable config. Mirrors
		// the schema Symfony's EscalatedSetting and .NET's
		// EscalatedSettings use.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			key VARCHAR(255) NOT NULL,
			value TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"settings"),

		// 23–26. Skills (admin-managed routing + agent proficiency). See
		// escalated-developer-context/domain-model/skills-management.md.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(100) NOT NULL,
			slug VARCHAR(100) NOT NULL,
			description TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"skills"),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			skill_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			tag_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			UNIQUE (skill_id, tag_id)
		)`, p+"skill_routing_tags", p+"skills", p+"tags"),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			skill_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			department_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			UNIQUE (skill_id, department_id)
		)`, p+"skill_routing_departments", p+"skills", p+"departments"),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			user_id %s NOT NULL,
			skill_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			proficiency SMALLINT NOT NULL DEFAULT 3 CHECK (proficiency >= 1 AND proficiency <= 5),
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (user_id, skill_id)
		)`, p+"agent_skills", userCol, p+"skills"),

		// 28. Newsletter lists
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			description TEXT,
			kind VARCHAR(50) NOT NULL,
			filter_json TEXT,
			created_by %s,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"newsletter_lists", userCol),

		// 29. Newsletter list members
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			list_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			contact_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			added_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			added_by %s,
			UNIQUE (list_id, contact_id)
		)`, p+"newsletter_list_members", p+"newsletter_lists", p+"contacts", userCol),

		// 30. Newsletter templates
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			theme VARCHAR(100) NOT NULL DEFAULT 'default',
			subject_template TEXT,
			body_markdown TEXT NOT NULL,
			merge_fields_schema TEXT,
			created_by %s,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"newsletter_templates", userCol),

		// 31. Newsletters
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			subject VARCHAR(255) NOT NULL,
			from_email VARCHAR(320) NOT NULL,
			from_name VARCHAR(255),
			reply_to VARCHAR(320),
			target_list_id BIGINT NOT NULL REFERENCES %s(id),
			template_id BIGINT REFERENCES %s(id) ON DELETE SET NULL,
			theme VARCHAR(100),
			body_markdown TEXT,
			status VARCHAR(50) NOT NULL DEFAULT 'draft',
			scheduled_at TIMESTAMPTZ,
			sent_at TIMESTAMPTZ,
			created_by %s,
			sent_by %s,
			summary_total INTEGER NOT NULL DEFAULT 0,
			summary_sent INTEGER NOT NULL DEFAULT 0,
			summary_opened INTEGER NOT NULL DEFAULT 0,
			summary_clicked INTEGER NOT NULL DEFAULT 0,
			summary_bounced INTEGER NOT NULL DEFAULT 0,
			summary_complained INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"newsletters", p+"newsletter_lists", p+"newsletter_templates", userCol, userCol),

		// 32. Newsletter deliveries
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			newsletter_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			contact_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			email_at_send VARCHAR(320) NOT NULL,
			status VARCHAR(50) NOT NULL DEFAULT 'pending',
			tracking_token VARCHAR(64) NOT NULL UNIQUE,
			sent_at TIMESTAMPTZ,
			opened_at TIMESTAMPTZ,
			last_clicked_at TIMESTAMPTZ,
			clicks_count INTEGER NOT NULL DEFAULT 0,
			bounce_reason TEXT,
			failure_reason TEXT,
			attempt_count INTEGER NOT NULL DEFAULT 0,
			claimed_at TIMESTAMPTZ,
			next_attempt_at TIMESTAMPTZ,
			is_test BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"newsletter_deliveries", p+"newsletters", p+"contacts"),
	}

	// Indexes (CREATE INDEX IF NOT EXISTS is supported by PostgreSQL 9.5+ and SQLite 3.3+)
	indexes := []string{
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sslp_name ON %s (name)", p, p+"sla_policies"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sslp_active ON %s (is_active)", p, p+"sla_policies"),

		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sdept_slug ON %s (slug)", p, p+"departments"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sdept_name ON %s (name)", p, p+"departments"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sdept_active ON %s (is_active)", p, p+"departments"),

		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%stag_name ON %s (name)", p, p+"tags"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%stag_slug ON %s (slug)", p, p+"tags"),

		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%stkt_ref ON %s (reference)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_status ON %s (status)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_priority ON %s (priority)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_type ON %s (ticket_type)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_requester ON %s (requester_type, requester_id)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_assigned ON %s (assigned_to)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_dept ON %s (department_id)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_sla ON %s (sla_breached)", p, p+"tickets"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%stkt_guest ON %s (guest_token)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_created ON %s (created_at)", p, p+"tickets"),

		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stsub_subject ON %s (subject_type, subject_id)", p, p+"ticket_subjects"),

		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%srpl_ticket ON %s (ticket_id)", p, p+"replies"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%srpl_author ON %s (author_type, author_id)", p, p+"replies"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%srpl_internal ON %s (is_internal)", p, p+"replies"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%srpl_pinned ON %s (is_pinned)", p, p+"replies"),

		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sact_ticket ON %s (ticket_id)", p, p+"ticket_activities"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sact_action ON %s (action)", p, p+"ticket_activities"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sact_causer ON %s (causer_type, causer_id)", p, p+"ticket_activities"),

		// New parity indexes
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sec_dept ON %s (department_id)", p, p+"email_channels"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sec_active ON %s (is_active)", p, p+"email_channels"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%scf_slug ON %s (slug)", p, p+"custom_fields"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scf_entity ON %s (entity_type)", p, p+"custom_fields"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%scfv_uniq ON %s (custom_field_id, entity_type, entity_id)", p, p+"custom_field_values"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sco_slug ON %s (slug)", p, p+"custom_objects"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scor_obj ON %s (custom_object_id)", p, p+"custom_object_records"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scor_linked ON %s (linked_entity_type, linked_entity_id)", p, p+"custom_object_records"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sal_entity ON %s (entity_type, entity_id)", p, p+"audit_logs"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sal_performer ON %s (performer_type, performer_id)", p, p+"audit_logs"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sal_created ON %s (created_at)", p, p+"audit_logs"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%shol_sched ON %s (business_schedule_id)", p, p+"holidays"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stf_user ON %s (user_id)", p, p+"two_factors"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%swf_trigger ON %s (trigger_event)", p, p+"workflows"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%swf_active ON %s (is_active)", p, p+"workflows"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%swfl_wf ON %s (workflow_id)", p, p+"workflow_logs"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%swfl_tkt ON %s (ticket_id)", p, p+"workflow_logs"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sda_pending ON %s (executed, execute_at)", p, p+"delayed_actions"),

		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%satt_ticket ON %s (ticket_id)", p, p+"attachments"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%satt_reply ON %s (reply_id)", p, p+"attachments"),
		// A hash, as PostgreSQL's default index refuses very long values.
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%satt_path ON %s USING hash (storage_path)", p, p+"attachments"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stkt_contact ON %s (contact_id)", p, p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scontact_user ON %s (user_id)", p, p+"contacts"),

		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%ssettings_key ON %s (key)", p, p+"settings"),

		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sskill_slug ON %s (slug)", p, p+"skills"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sskill_name ON %s (name)", p, p+"skills"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%ssrt_skill ON %s (skill_id)", p, p+"skill_routing_tags"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%ssrt_tag ON %s (tag_id)", p, p+"skill_routing_tags"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%ssrd_skill ON %s (skill_id)", p, p+"skill_routing_departments"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%ssrd_dept ON %s (department_id)", p, p+"skill_routing_departments"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sas_user ON %s (user_id)", p, p+"agent_skills"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sas_skill ON %s (skill_id)", p, p+"agent_skills"),

		// Newsletter system
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%snl_kind ON %s (kind)", p, p+"newsletter_lists"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%snlm_contact ON %s (contact_id)", p, p+"newsletter_list_members"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%snlt_theme ON %s (theme)", p, p+"newsletter_templates"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sn_status ON %s (status)", p, p+"newsletters"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sn_sched ON %s (status, scheduled_at)", p, p+"newsletters"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%snd_nl_status ON %s (newsletter_id, status)", p, p+"newsletter_deliveries"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%snd_status_claimed ON %s (status, claimed_at)", p, p+"newsletter_deliveries"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scontact_opt_out ON %s (marketing_opt_out_at)", p, p+"contacts"),
	}

	stmts = append(append(append(stmts, indexes...), engineAddonStatements(p, userCol)...), ticketStatusStatements(p)...)
	stmts = append(stmts, importStatements(p, userCol)...)
	stmts = append(stmts, pluginStatements(p)...)
	stmts = append(stmts, roleStatements(p, userCol)...)
	stmts = append(stmts, savedViewStatements(p, userCol)...)
	stmts = append(stmts, agentPanelStatements(p)...)
	stmts = append(stmts, ssoStatements(p)...)
	stmts = append(stmts, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		delivery_key VARCHAR(64) PRIMARY KEY,
		lease VARCHAR(32) NOT NULL,
		claimed_at BIGINT NOT NULL,
		outcome VARCHAR(32) NOT NULL DEFAULT '',
		ticket_id BIGINT NOT NULL DEFAULT 0,
		reply_id BIGINT NOT NULL DEFAULT 0,
		reason VARCHAR(64) NOT NULL DEFAULT '',
		internal_note BOOLEAN NOT NULL DEFAULT FALSE
	)`, p+"inbound_receipts"))
	return append(stmts, aiStatements(p)...)
}

// aiStatements create AI assist's tables (docs/ai-assist.md), after
// escalated-laravel's create_escalated_ai_connections_table and
// create_escalated_ai_requests_table: the provider connections, each API key
// sealed with the install secret, and the usage log, one row per request an
// agent makes. The log has no foreign keys: a row outlives the ticket, the
// connection and the user it names. prompt and response are filled only
// while ai_log_content is on, sealed like the keys.
func aiStatements(p string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(100) NOT NULL,
			driver VARCHAR(32) NOT NULL,
			base_url VARCHAR(500) NOT NULL,
			api_key TEXT,
			model VARCHAR(200) NOT NULL,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"ai_connections"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			user_id VARCHAR(255),
			ticket_id BIGINT,
			ai_connection_id BIGINT,
			feature VARCHAR(32) NOT NULL,
			model VARCHAR(200),
			input_tokens INTEGER,
			output_tokens INTEGER,
			duration_ms INTEGER,
			status VARCHAR(16) NOT NULL,
			error VARCHAR(500),
			prompt TEXT,
			response TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"ai_requests"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sai_req_created ON %s (created_at)", p, p+"ai_requests"),
	}
}

// savedViewStatements create the agents' saved ticket views, after
// escalated-laravel's create_escalated_saved_views_table: a named set of list
// filters, owned by a host user (no foreign key to the host's users) and
// optionally shared with every agent. position orders the views in the rail.
func savedViewStatements(p, userCol string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			filters TEXT NOT NULL,
			user_id %s,
			is_shared BOOLEAN NOT NULL DEFAULT FALSE,
			is_default BOOLEAN NOT NULL DEFAULT FALSE,
			position INTEGER NOT NULL DEFAULT 0,
			icon VARCHAR(255),
			color VARCHAR(255),
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"saved_views", userCol),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%ssv_user_shared ON %s (user_id, is_shared)", p, p+"saved_views"),
	}
}

// agentPanelStatements create the agent panel's tables (ADR
// 2026-11-05-agent-panel-data): ticket_reads (when each agent last read a
// ticket; a NULL last_read_at is a ticket marked unread), customer_presence
// (when a customer was last seen on the portal or the widget), notifications
// (the agents' in-app notifications) and agent_statuses (each agent's own
// online / away / offline status). User ids are stored as text, whatever the
// host's key type. tickets.last_customer_activity_at is added by
// upgradeTicketAccess.
func agentPanelStatements(p string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			user_id VARCHAR(255) NOT NULL,
			last_read_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (user_id, ticket_id)
		)`, p+"ticket_reads", p+"tickets"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stread_ticket ON %s (ticket_id)", p, p+"ticket_reads"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			subject_type VARCHAR(32) NOT NULL,
			subject_id VARCHAR(255) NOT NULL,
			last_seen_at TIMESTAMPTZ NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (subject_type, subject_id)
		)`, p+"customer_presence"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(64) PRIMARY KEY,
			user_id VARCHAR(255) NOT NULL,
			type VARCHAR(64) NOT NULL,
			data TEXT NOT NULL,
			read_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"notifications"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%snotif_user ON %s (user_id, read_at)", p, p+"notifications"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			user_id VARCHAR(255) PRIMARY KEY,
			status VARCHAR(20) NOT NULL DEFAULT 'offline',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"agent_statuses"),
	}
}

// ssoStatements create the single-use SSO message IDs (ADR
// 2026-10-29-configurable-access-features): AuthnRequest IDs Escalated
// issued, and SAML assertion IDs and JWT jtis it accepted. expires_at is
// Unix seconds; expired rows are pruned on write.
func ssoStatements(p string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			kind VARCHAR(32) NOT NULL,
			message_id VARCHAR(191) NOT NULL,
			expires_at BIGINT NOT NULL
		)`, p+"sso_message_ids"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%ssso_msg_kind_id ON %s (kind, message_id)", p, p+"sso_message_ids"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%ssso_msg_expires ON %s (expires_at)", p, p+"sso_message_ids"),
	}
}

// roleStatements create escalated-laravel's roles & permissions tables
// (ADR 2026-10-29-configurable-access-features): roles, permissions,
// role_permission and role_user. role_user.user_id follows
// ESCALATED_USER_KEY_TYPE. The permissions and system roles are seeded by
// access.Store.Seed (Escalated.Roles().Seed), not here.
func roleStatements(p, userCol string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			description TEXT,
			is_system BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"roles"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sroles_slug ON %s (slug)", p, p+"roles"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			"group" VARCHAR(255) NOT NULL,
			description TEXT
		)`, p+"permissions"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%spermissions_slug ON %s (slug)", p, p+"permissions"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			role_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			permission_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			PRIMARY KEY (role_id, permission_id)
		)`, p+"role_permission", p+"roles", p+"permissions"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			user_id %s NOT NULL,
			role_id BIGINT NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			PRIMARY KEY (user_id, role_id)
		)`, p+"role_user", userCol, p+"roles"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%srole_user_role ON %s (role_id)", p, p+"role_user"),
	}
}

// pluginStatements create the plugin contract's tables
// (escalated-developer-context domain-model/plugin-contract.md):
// plugins holds activation, one row per plugin slug that has ever been
// activated, and plugin_store holds what ctx.store and ctx.config write, keyed
// by the plugin's name. data is JSONB on PostgreSQL and TEXT on SQLite (see
// sqliteMigrationStatements). The (plugin, collection, key) index uses the
// lengths the contract gives, which stay inside MySQL's index limit too.
func pluginStatements(p string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			slug VARCHAR(255) NOT NULL,
			is_active BOOLEAN NOT NULL DEFAULT FALSE,
			activated_at TIMESTAMPTZ,
			deactivated_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"plugins"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%splugins_slug ON %s (slug)", p, p+"plugins"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			plugin VARCHAR(191) NOT NULL,
			collection VARCHAR(100) NOT NULL,
			key VARCHAR(191),
			data JSONB NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"plugin_store"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%splugin_store_lookup ON %s (plugin, collection, key)", p, p+"plugin_store"),
	}
}

// importStatements create the import framework's tables, as escalated-laravel's:
// import_jobs (status, sealed credentials, mappings, progress, error log) and
// import_source_maps (which Escalated record each source record became). The
// job id is a UUID string made by services.ImportService.
func importStatements(p, userCol string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(36) PRIMARY KEY,
			user_id %s,
			platform VARCHAR(50) NOT NULL,
			status VARCHAR(30) NOT NULL DEFAULT 'pending',
			credentials TEXT,
			field_mappings TEXT,
			progress TEXT,
			error_log TEXT,
			started_at TIMESTAMPTZ,
			completed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"import_jobs", userCol),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%simport_job_status ON %s (status)", p, p+"import_jobs"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			import_job_id VARCHAR(36) NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
			entity_type VARCHAR(50) NOT NULL,
			source_id VARCHAR(191) NOT NULL,
			escalated_id VARCHAR(191) NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"import_source_maps", p+"import_jobs"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%simport_source_map ON %s (import_job_id, entity_type, source_id)", p, p+"import_source_maps"),
	}
}

// ticketStatusStatements create the custom ticket statuses table (Laravel's
// escalated_ticket_statuses plus is_system). It is created here, before
// upgradeTicketAccess adds tickets.ticket_status_id, which references it; the
// system rows are seeded there.
func ticketStatusStatements(p string) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			label VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			category VARCHAR(32) NOT NULL,
			color VARCHAR(20) NOT NULL DEFAULT '#6b7280',
			description TEXT,
			position INTEGER NOT NULL DEFAULT 0,
			is_default BOOLEAN NOT NULL DEFAULT FALSE,
			is_system BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"ticket_statuses"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sticket_status_slug ON %s (slug)", p, p+"ticket_statuses"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sticket_status_category ON %s (category, position)", p, p+"ticket_statuses"),
	}
}

// engineAddonStatements returns the engine-domain tables (escalation,
// satisfaction, capacity, ticket links, side conversations) that previously
// shipped only as goose .sql files and were therefore NOT created by the
// inline Migrate path the library actually runs. Column types match those
// .sql definitions (INTEGER flags/counts, TEXT user columns) so the existing
// handlers behave identically. Mirrors the create_* .sql migrations.
func engineAddonStatements(p, userCol string) []string {
	return []string{
		// Escalation rules (time-based). sort_order/is_active avoid the SQL
		// reserved word `order`; the JSON contract exposes order/is_active.
		// is_active is left as shipped here; on PostgreSQL
		// postgresUpgradeStatements converts it to BOOLEAN.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			description TEXT,
			trigger_type VARCHAR(255),
			conditions TEXT NOT NULL DEFAULT '[]',
			actions TEXT NOT NULL DEFAULT '[]',
			sort_order INTEGER NOT NULL DEFAULT 0,
			is_active INTEGER NOT NULL DEFAULT 1,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"escalation_rules"),

		// Satisfaction ratings (CSAT) — one per ticket.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL,
			rating INTEGER NOT NULL,
			comment TEXT,
			rated_by_type TEXT,
			rated_by_id TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"satisfaction_ratings"),

		// Per-agent, per-channel concurrent capacity.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			user_id TEXT NOT NULL,
			channel VARCHAR(64) NOT NULL DEFAULT 'default',
			max_concurrent INTEGER NOT NULL DEFAULT 10,
			current_count INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"agent_capacity"),

		// Typed links between tickets.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			parent_ticket_id BIGINT NOT NULL,
			child_ticket_id BIGINT NOT NULL,
			link_type VARCHAR(32) NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"ticket_links"),

		// Side conversation threads.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL,
			subject VARCHAR(255) NOT NULL,
			channel VARCHAR(32) NOT NULL DEFAULT 'internal',
			status VARCHAR(32) NOT NULL DEFAULT 'open',
			created_by TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"side_conversations"),

		// Side conversation replies.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			side_conversation_id BIGINT NOT NULL,
			body TEXT NOT NULL,
			author_id TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"side_conversation_replies"),

		// Knowledge base — article categories (optionally nested).
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			parent_id BIGINT,
			position INTEGER NOT NULL DEFAULT 0,
			description TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"article_categories"),

		// Knowledge base — articles (draft/published, with counters).
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			category_id BIGINT,
			title VARCHAR(255) NOT NULL,
			slug VARCHAR(255) NOT NULL,
			body TEXT,
			status VARCHAR(32) NOT NULL DEFAULT 'draft',
			author_id TEXT,
			view_count INTEGER NOT NULL DEFAULT 0,
			helpful_count INTEGER NOT NULL DEFAULT 0,
			not_helpful_count INTEGER NOT NULL DEFAULT 0,
			published_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"articles"),

		// Live chat: sessions, their routing rules and the chat_messages
		// table the stores read and write (chat text itself is stored as
		// ticket replies). The chat stores and services shipped without these
		// tables, so starting a chat from the widget failed on every install.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			ticket_id BIGINT NOT NULL,
			status INTEGER NOT NULL DEFAULT 0,
			agent_id %s,
			visitor_user_agent TEXT,
			visitor_ip VARCHAR(64),
			visitor_page_url TEXT,
			agent_joined_at TIMESTAMPTZ,
			last_activity_at TIMESTAMPTZ,
			ended_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"chat_sessions", userCol),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			chat_session_id BIGINT NOT NULL,
			sender_type VARCHAR(32) NOT NULL,
			sender_id BIGINT,
			body TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"chat_messages"),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			strategy VARCHAR(32) NOT NULL DEFAULT 'round_robin',
			department_id BIGINT,
			agent_ids TEXT,
			priority INTEGER NOT NULL DEFAULT 0,
			max_concurrent_chats INTEGER NOT NULL DEFAULT 5,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"chat_routing_rules"),

		// REST API bearer tokens (escalated-laravel api_tokens). token is the
		// SHA-256 digest of the token, never the token itself; abilities is a
		// JSON list of agent, admin and *.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			user_id %s NOT NULL,
			name VARCHAR(255) NOT NULL,
			token VARCHAR(64) NOT NULL,
			abilities TEXT,
			last_used_at TIMESTAMPTZ,
			last_used_ip VARCHAR(45),
			expires_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"api_tokens", userCol),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			digest VARCHAR(64) PRIMARY KEY,
			user_id %s NOT NULL,
			challenge VARCHAR(43) NOT NULL,
			redirect_uri VARCHAR(255) NOT NULL,
			extension_id VARCHAR(32) NOT NULL,
			client_name VARCHAR(64) NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL,
			used BOOLEAN NOT NULL DEFAULT FALSE,
			issued_token_id BIGINT
		)`, p+"extension_codes", userCol),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sextcode_expiry ON %s (expires_at)", p, p+"extension_codes"),

		// Indexes
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sapitok_token ON %s (token)", p, p+"api_tokens"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sapitok_user ON %s (user_id)", p, p+"api_tokens"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%schat_ticket ON %s (ticket_id)", p, p+"chat_sessions"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%schat_agent_status ON %s (agent_id, status)", p, p+"chat_sessions"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%schatmsg_session ON %s (chat_session_id)", p, p+"chat_messages"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sesc_active ON %s (is_active)", p, p+"escalation_rules"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%ssat_ticket ON %s (ticket_id)", p, p+"satisfaction_ratings"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%scap_user_channel ON %s (user_id, channel)", p, p+"agent_capacity"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scap_user ON %s (user_id)", p, p+"agent_capacity"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%stl_unique ON %s (parent_ticket_id, child_ticket_id, link_type)", p, p+"ticket_links"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stl_parent ON %s (parent_ticket_id)", p, p+"ticket_links"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%stl_child ON %s (child_ticket_id)", p, p+"ticket_links"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%ssc_ticket ON %s (ticket_id)", p, p+"side_conversations"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sscr_conv ON %s (side_conversation_id)", p, p+"side_conversation_replies"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sac_slug ON %s (slug)", p, p+"article_categories"),
		fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%sart_slug ON %s (slug)", p, p+"articles"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sart_status ON %s (status)", p, p+"articles"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sart_category ON %s (category_id)", p, p+"articles"),

		// Automations (admin, time-based) and Macros (agent, manual) previously
		// shipped ONLY as goose .sql files, which the inline Migrate path never
		// loads — so a fresh install had no escalated_automations/escalated_macros
		// tables and automation_runner/macro_service crashed on first use. active
		// and is_shared are BOOLEAN (not the goose INTEGER) to match the runtime
		// `WHERE active = TRUE` / `WHERE is_shared = TRUE` queries under PostgreSQL.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			description TEXT,
			conditions TEXT NOT NULL DEFAULT '[]',
			actions TEXT NOT NULL DEFAULT '[]',
			active BOOLEAN NOT NULL DEFAULT TRUE,
			position INTEGER NOT NULL DEFAULT 0,
			last_run_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"automations"),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			description TEXT,
			actions TEXT NOT NULL DEFAULT '[]',
			is_shared BOOLEAN NOT NULL DEFAULT TRUE,
			created_by %s,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"macros", userCol),

		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%sauto_active ON %s (active)", p, p+"automations"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%smac_shared ON %s (is_shared)", p, p+"macros"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%smac_created_by ON %s (created_by)", p, p+"macros"),

		// Canned responses (agent-reusable reply templates). Ports the Laravel
		// create_escalated_canned_responses migration: title/body/category with
		// a nullable creator and a shared/private visibility flag. is_shared is
		// BOOLEAN (not INTEGER) to match the runtime `WHERE is_shared = TRUE`
		// query the service uses under PostgreSQL, consistent with macros above.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			title VARCHAR(255) NOT NULL,
			body TEXT NOT NULL,
			category VARCHAR(255),
			is_shared BOOLEAN NOT NULL DEFAULT TRUE,
			created_by %s,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"canned_responses", userCol),

		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scr_shared ON %s (is_shared)", p, p+"canned_responses"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scr_created_by ON %s (created_by)", p, p+"canned_responses"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%scr_category ON %s (category)", p, p+"canned_responses"),

		// Outbound webhooks (event subscriptions) and their per-attempt delivery
		// log. active is BOOLEAN (not INTEGER) to match the WebhookDispatcher's
		// `WHERE active = TRUE` query under PostgreSQL, consistent with the
		// automations/macros tables above. Mirrors the Laravel reference schema
		// (create_escalated_webhooks_table): events is a JSON array of event
		// names, secret is nullable and enables HMAC-SHA256 signing.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			url VARCHAR(255) NOT NULL,
			events TEXT NOT NULL DEFAULT '[]',
			secret VARCHAR(255),
			active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"webhooks"),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			webhook_id BIGINT NOT NULL,
			event VARCHAR(255) NOT NULL,
			payload TEXT,
			response_code INTEGER,
			response_body TEXT,
			attempts INTEGER NOT NULL DEFAULT 0,
			delivered_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`, p+"webhook_deliveries"),

		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%swh_active ON %s (active)", p, p+"webhooks"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%swhd_webhook ON %s (webhook_id)", p, p+"webhook_deliveries"),
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%swhd_webhook_event ON %s (webhook_id, event)", p, p+"webhook_deliveries"),

		// NOTE: the event-driven Workflow tables (workflows, workflow_logs,
		// delayed_actions) are created by the main migrationStatements above
		// (items 17-19) — they are NOT re-declared here. The WorkflowRunner and
		// admin CRUD handler wired in this change target that existing schema:
		// workflow_logs records a per-run row keyed by (workflow_id, ticket_id)
		// with a status string + actions_executed JSON. See the workflow tables
		// regression in workflow_tables_test.go.
	}
}

// MigrateSQLite runs migrations with SQLite-compatible syntax.
// SQLite does not support BIGSERIAL, so this version uses INTEGER PRIMARY KEY.
func MigrateSQLite(db *sql.DB, prefix string) error {
	return MigrateSQLiteWith(db, prefix, Options{})
}

// MigrateSQLiteWith is MigrateSQLite with options (see MigrateWith).
func MigrateSQLiteWith(db *sql.DB, prefix string, opts Options) error {
	userCol := opts.userIDColumnType()
	for _, stmt := range sqliteMigrationStatements(prefix, userCol) {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migration error: %w\nSQL: %s", err, stmt)
		}
	}
	return upgradeTicketAccess(db, prefix, false, userCol)
}

func sqliteMigrationStatements(p, userCol string) []string {
	// Take the PostgreSQL statements and adapt for SQLite
	stmts := migrationStatements(p, userCol)
	var result []string
	for _, s := range stmts {
		// SQLite has no TIMESTAMPTZ, and its type affinity does not recognise
		// the name -- the column becomes TEXT and a scan into time.Time fails.
		// It has no time zones to get wrong either, so plain TIMESTAMP is both
		// the only option and the right one.
		s = strings.ReplaceAll(s, "TIMESTAMPTZ", "TIMESTAMP")
		s = strings.ReplaceAll(s, "BIGSERIAL", "INTEGER")
		s = strings.ReplaceAll(s, "BIGINT", "INTEGER")
		s = strings.ReplaceAll(s, "SMALLINT", "INTEGER")
		s = strings.ReplaceAll(s, "BOOLEAN", "INTEGER")
		s = strings.ReplaceAll(s, "VARCHAR(100)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(255)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(64)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(50)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(45)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(32)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(20)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(7)", "TEXT")
		s = strings.ReplaceAll(s, "VARCHAR(320)", "TEXT")
		s = strings.ReplaceAll(s, "JSONB", "TEXT")
		s = strings.ReplaceAll(s, " USING hash", "")
		result = append(result, s)
	}
	return result
}
