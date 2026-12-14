//go:build conformance

package router_test

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
	"github.com/escalated-dev/escalated-go/services/email"
)

func TestStaffConformance(t *testing.T) {
	for _, mount := range []string{"chi", "stdlib"} {
		t.Run(mount, func(t *testing.T) {
			f := newMCPFixture(t, true, func(c *escalated.Config) {
				c.APITokensEnabled = true
				c.SkillAgentDirectory = workspaceAgents{}
			})
			_, err := f.esc.NewTicketService().Create(t.Context(), services.CreateTicketInput{
				Subject: "Extra ticket", Description: "Help", GuestName: ptr("Customer"), GuestEmail: ptr("customer@conformance.test"),
			})
			if err != nil {
				t.Fatal(err)
			}
			canned := services.NewCannedResponseService(f.esc.Config.DB, nil)
			agent := models.UserID(uiAgent)
			if err := canned.Create(&models.CannedResponse{Title: "Greeting", Body: "Hello!", IsShared: true, CreatedBy: &agent}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.esc.Config.DB.ExecContext(t.Context(), "INSERT INTO escalated_macros (name, actions) VALUES (?, ?)", "Raise priority", `[{"type":"priority","value":"high"}]`); err != nil {
				t.Fatal(err)
			}
			runSharedSuite(t, f, f.h[mount])
		})
	}
}

func runSharedSuite(t *testing.T, f *mcpFixture, h http.Handler) {
	t.Helper()
	path := os.Getenv("ESCALATED_CONFORMANCE_DIR")
	if path == "" {
		t.Fatal("Set ESCALATED_CONFORMANCE_DIR to the installed HTTP suite")
	}
	pages, err := filepath.Abs("../testdata/escalated-pages.json")
	if err != nil {
		t.Fatal(err)
	}
	secret := func() string {
		var buf [32]byte
		rand.Read(buf[:])
		return hex.EncodeToString(buf[:])
	}
	session, inbound := secret(), secret()
	receiver := handlers.NewInboundEmailHandler(f.esc.InboundEmailService(inboundTickets{f.esc.NewTicketService()}), inbound, &email.PostmarkInboundParser{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(headerUser)
		r.Header.Del(headerRole)
		if c, err := r.Cookie("staff_test"); err == nil && c.Value == session {
			r.Header.Set(headerUser, wsAdmin)
			r.Header.Set(headerRole, "admin")
		}
		if r.URL.Path == "/inbound" {
			receiver.Inbound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	issue := func() string {
		code, err := f.esc.APITokens().ApproveExtension(t.Context(), uiAgent, "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM", extensionURI, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "Conformance")
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	fixture := map[string]string{
		"URL":             server.URL + extensionAPI,
		"TOKEN":           f.newToken(t, uiAgent, "", nil, "agent"),
		"REVOCABLE_TOKEN": f.newToken(t, uiAgent, "", nil, "agent"),
		"ADMIN_TOKEN":     f.newToken(t, wsAdmin, "", nil, "admin", "agent"),
		"MCP_TOKEN":       f.token,
		"POSTMARK_TOKEN":  inbound,
		"POSTMARK_AUTH":   "inbound-secret",
		"POSTMARK_PATH":   "/inbound?adapter=postmark",
		"WEB_SESSION":     "staff_test=" + session, "WEB_PREFIX": "/escalated", "PAGES": pages,
		"CONNECT_CODE": issue(), "CONNECT_CODE_2": issue(),
		"CONNECT_REDIRECT_URI": extensionURI, "CONNECT_VERIFIER": extensionVerifier,
		"FORBIDDEN_TRANSITION": "open:live",
	}
	for _, suite := range []string{"test", "test:mail", "test:mcp", "test:ui"} {
		if suite == "test:mail" {
			fixture["TOKEN"] = f.newToken(t, uiAgent, "", nil, "agent")
		}
		cmd := exec.CommandContext(t.Context(), "npm", "run", suite)
		cmd.Dir = path
		cmd.Env = os.Environ()
		for k, v := range fixture {
			cmd.Env = append(cmd.Env, "ESCALATED_CONFORMANCE_"+k+"="+v)
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Errorf("%s: %v", suite, err)
		}
	}
}
