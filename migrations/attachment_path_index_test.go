package migrations

import (
	"slices"
	"testing"
)

// PostgreSQL's default index refuses values over about 2.7 KB, and a storage
// path has no length limit. SQLite has one kind of index only.
func TestAttachmentPathIndexTakesLongPaths(t *testing.T) {
	const index = "CREATE INDEX IF NOT EXISTS idx_escalated_att_path ON escalated_attachments"
	if !slices.Contains(migrationStatements("escalated_", "TEXT"), index+" USING hash (storage_path)") {
		t.Error("PostgreSQL: no hash index on storage_path")
	}
	if !slices.Contains(sqliteMigrationStatements("escalated_", "TEXT"), index+" (storage_path)") {
		t.Error("SQLite: no index on storage_path")
	}
}
