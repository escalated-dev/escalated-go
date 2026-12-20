package router_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/models"
)

// Staff API contract v1: a usable macro answers `Macro "<name>" applied.`;
// an unknown macro, or one that is neither shared nor the caller's, is 404;
// a missing or non-integer macro_id is 422.
func TestStaffMacroContract(t *testing.T) {
	f := newMCPFixture(t, true, func(c *escalated.Config) { c.APITokensEnabled = true })
	for _, q := range []string{
		"INSERT INTO escalated_macros (id,name,actions,is_shared) VALUES (9724,'Lower priority','[{\"type\":\"priority\",\"value\":\"low\"}]',TRUE)",
		"INSERT INTO escalated_macros (id,name,actions,is_shared,created_by) VALUES (9725,'Private','[{\"type\":\"priority\",\"value\":\"urgent\"}]',FALSE,'901')",
	} {
		if _, err := f.esc.Config.DB.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	token := f.newToken(t, uiAgent, "", nil, "agent")
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		path := "/escalated/api/tickets/" + f.ticket.Reference + "/macro"
		for _, test := range []struct {
			body string
			want int
		}{
			{`{"macro_id":9725}`, http.StatusNotFound},
			{`{"macro_id":2147483000}`, http.StatusNotFound},
			{`{}`, http.StatusUnprocessableEntity},
			{`{"macro_id":"abc"}`, http.StatusUnprocessableEntity},
			{`{"macro_id":1.5}`, http.StatusUnprocessableEntity},
		} {
			if rec := bearer(h, "POST", path, token, test.body); rec.Code != test.want {
				t.Errorf("%s: got %d, want %d: %s", test.body, rec.Code, test.want, rec.Body.String())
			}
		}
		rec := bearer(h, "POST", path, token, `{"macro_id":9724}`)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"message":"Macro \"Lower priority\" applied."`) {
			t.Fatalf("apply: got %d %s", rec.Code, rec.Body.String())
		}
	})
}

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
