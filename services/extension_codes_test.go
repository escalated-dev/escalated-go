package services

import (
	"context"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/models"
)

func TestExtensionGrantsCheckStaffExpiryAndRedirect(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Now()
	svc := &APITokenService{DB: db, Prefix: testdb.Prefix, Now: func() time.Time { return now }}
	const uri = "https://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.chromiumapp.org/"
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	for _, scenario := range []string{"expired", "changed callback", "lost staff"} {
		code, err := svc.ApproveExtension(ctx, "900", "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM", uri, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
		if err != nil {
			t.Fatal(err)
		}
		redirect := uri
		if scenario == "expired" {
			now = now.Add(61 * time.Second)
		}
		if scenario == "changed callback" {
			redirect = uri + "changed"
		}
		for i := range 2 {
			plain, _, err := svc.ExchangeExtension(ctx, code, redirect, verifier, func(id models.UserID) (bool, error) { return i == 1 || scenario != "lost staff", nil })
			if err != nil || plain != "" {
				t.Fatalf("%s attempt %d: unexpected redemption or error %v", scenario, i, err)
			}
			redirect = uri
		}
	}
}
