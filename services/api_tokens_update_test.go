package services

import (
	"context"
	"testing"

	"github.com/escalated-dev/escalated-go/internal/testdb"
)

// Also on PostgreSQL installs that made the abilities column jsonb.
func TestAPITokenUpdateCheckedComparesAbilities(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	if testdb.Dialect(t) != "sqlite" {
		if _, err := db.Exec(`ALTER TABLE escalated_api_tokens ALTER COLUMN abilities TYPE jsonb USING abilities::jsonb`); err != nil {
			t.Fatal(err)
		}
	}
	tokens := &APITokenService{DB: db, Prefix: testdb.Prefix}
	checked, _, err := tokens.Create(ctx, "1", "T", []string{"agent", "admin"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := tokens.UpdateChecked(ctx, checked, nil, []string{"agent"}); !ok || err != nil {
		t.Fatalf("unchanged since: %v %v", ok, err)
	}
	if ok, err := tokens.UpdateChecked(ctx, checked, nil, []string{"*"}); ok || err != nil {
		t.Errorf("changed since: %v %v", ok, err)
	}
	got, err := tokens.Get(ctx, checked.ID)
	if err != nil || len(got.Abilities) != 1 || got.Abilities[0] != "agent" {
		t.Errorf("%+v %v", got, err)
	}
}
