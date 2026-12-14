package router_test

import (
	"context"
	"net/http"
	"testing"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/models"
)

func TestStaffActionPermissions(t *testing.T) {
	f := newMCPFixture(t, true, func(c *escalated.Config) {
		c.APITokensEnabled = true
		c.StaffPermissions = func(context.Context, models.UserID) ([]string, error) {
			return []string{"ticket.view", "ticket.edit", "macro.view", "reply.create"}, nil
		}
	})
	_, err := f.esc.Config.DB.ExecContext(t.Context(), "INSERT INTO escalated_macros (id,name,actions,is_shared) VALUES (9723,'Close ticket','[{\"type\":\"status\",\"value\":\"closed\"}]',TRUE)")
	if err != nil {
		t.Fatal(err)
	}
	token := f.newToken(t, uiAgent, "", nil, "agent")
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		path := "/escalated/api/tickets/" + f.other.Reference
		for _, test := range []struct{ method, suffix, body string }{
			{"PATCH", "/status", `{"status":"closed"}`},
			{"POST", "/reply", `{"body":"Private","is_internal_note":true}`},
			{"POST", "/assign", `{"agent_id":900}`},
			{"DELETE", "", ""},
			{"POST", "/macro", `{"macro_id":9723}`},
		} {
			if rec := bearer(h, test.method, path+test.suffix, token, test.body); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s: got %d, want 403", test.method, test.suffix, rec.Code)
			}
		}
	})
}
