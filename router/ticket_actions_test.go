package router_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

func (f *uiFixture) insert(t *testing.T, q string, args ...any) int64 {
	t.Helper()
	res, err := sqldialect.ExecInsert(f.esc.Config.DB, q, args...)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// While roles & permissions is on, a macro needs the permission of each of
// its actions, and one that is refused changes nothing.
func TestMacroActionsNeedTheirOwnPermission(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, name := range []string{"chi", "stdlib"} {
			t.Run(name, func(t *testing.T) {
				f := newRolesFixture(t, rolesOn(on))
				f.customRole(t, staffNoRole, "ticket.view", "ticket.edit", "macro.view")
				h := f.mounts()[name]
				mixed := f.insert(t, `INSERT INTO escalated_macros (name, actions, is_shared) VALUES (?, ?, ?)`, "Answer", `[{"type":"priority","value":"low"},{"type":"reply","value":"From a macro"}]`, true)
				closing := f.insert(t, `INSERT INTO escalated_macros (name, actions, is_shared) VALUES (?, ?, ?)`, "Close", `[{"type":"status","value":"closed"}]`, true)
				plain := f.insert(t, `INSERT INTO escalated_macros (name, actions, is_shared) VALUES (?, ?, ?)`, "Low", `[{"type":"priority","value":"low"}]`, true)

				apply := func(user string, id int64) []int {
					base := "/escalated/agent/tickets/" + itoa(f.ticket.ID)
					return []int{
						sendAPI(h, http.MethodPost, base+"/macro", user, "agent", `{"macro_id":`+itoa(id)+`}`).Code,
						sendAPI(h, http.MethodPost, base+"/macros/"+itoa(id)+"/apply", user, "agent", "").Code,
					}
				}
				for _, id := range []int64{mixed, closing} {
					for _, code := range apply(staffNoRole, id) {
						if on != (code == http.StatusForbidden) || !on && code >= 400 {
							t.Errorf("roles on %v, macro %d: %d", on, id, code)
						}
					}
				}
				private := f.insert(t, `INSERT INTO escalated_macros (name, actions, is_shared, created_by) VALUES (?, ?, ?, ?)`, "Mine", `[{"type":"priority","value":"low"}]`, false, uiAgent)
				url := "/escalated/agent/tickets/" + itoa(f.ticket.ID) + "/macros/" + itoa(private) + "/apply"
				if code := sendAPI(h, http.MethodPost, url, staffNoRole, "agent", "").Code; code != http.StatusNotFound {
					t.Errorf("another agent's private macro: %d", code)
				}
				if !on {
					if code := sendAPI(h, http.MethodPost, url, uiAgent, "agent", "").Code; code >= 400 {
						t.Errorf("the agent's own private macro: %d", code)
					}
					return
				}
				if got := f.reload(t); got.Priority != models.PriorityUrgent || got.Status == models.StatusClosed {
					t.Errorf("a refused macro changed the ticket: priority %d status %d", got.Priority, got.Status)
				}
				if n := f.count(t, "replies", "body = ?", "From a macro"); n != 0 {
					t.Errorf("a refused macro replied %d time(s)", n)
				}
				for _, code := range apply(staffNoRole, plain) {
					if code >= 400 {
						t.Errorf("a macro within the user's permissions: %d", code)
					}
				}
				for _, code := range apply(uiAgent, mixed) {
					if code >= 400 {
						t.Errorf("the full admin's macro: %d", code)
					}
				}
			})
		}
	}
}

// Side conversations and links are changed only through their own ticket.
func TestSideConversationsAndLinksBelongToTheirTicket(t *testing.T) {
	for _, name := range []string{"chi", "stdlib"} {
		for _, area := range []string{"agent", "admin"} {
			t.Run(name+" "+area, func(t *testing.T) {
				f := newUIFixture(t)
				h := f.mounts()[name]
				third, err := f.esc.NewTicketService().Create(context.Background(), services.CreateTicketInput{Subject: "Third", Description: "x"})
				if err != nil {
					t.Fatal(err)
				}
				conversation := f.insert(t, `INSERT INTO escalated_side_conversations (ticket_id, subject) VALUES (?, 'Aside')`, f.ticket.ID)
				link := f.insert(t, `INSERT INTO escalated_ticket_links (parent_ticket_id, child_ticket_id, link_type) VALUES (?, ?, 'related')`, f.ticket.ID, third.ID)
				call := func(ticket int64, method, path, body string) int {
					return sendAPI(h, method, "/escalated/"+area+"/tickets/"+itoa(ticket)+path, uiAgent, area, body).Code
				}
				side := "/side-conversations/" + itoa(conversation)

				if code := call(f.other.ID, http.MethodPost, side+"/reply", `{"body":"Hi"}`); code != http.StatusNotFound {
					t.Errorf("reply through another ticket: %d", code)
				}
				if code := call(f.other.ID, http.MethodPost, side+"/close", ""); code != http.StatusNotFound {
					t.Errorf("close through another ticket: %d", code)
				}
				if code := call(f.other.ID, http.MethodDelete, "/links/"+itoa(link), ""); code != http.StatusNotFound {
					t.Errorf("unlink through another ticket: %d", code)
				}
				if f.count(t, "side_conversation_replies", "side_conversation_id = ?", conversation) != 0 ||
					f.count(t, "side_conversations", "id = ? AND status = 'closed'", conversation) != 0 ||
					f.count(t, "ticket_links", "id = ?", link) != 1 {
					t.Error("a refused request changed something")
				}

				if code := call(f.ticket.ID, http.MethodPost, side+"/reply", `{"body":"Hi"}`); code != http.StatusCreated {
					t.Errorf("reply: %d", code)
				}
				if code := call(f.ticket.ID, http.MethodPost, side+"/close", ""); code != http.StatusOK {
					t.Errorf("close: %d", code)
				}
				// Either end of a link may remove it.
				if code := call(third.ID, http.MethodDelete, "/links/"+itoa(link), ""); code != http.StatusNoContent {
					t.Errorf("unlink: %d", code)
				}
			})
		}
	}
}
