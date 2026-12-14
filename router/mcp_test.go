package router_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

// The MCP server (docs/mcp.md), after escalated-laravel's
// tests/Feature/Mcp: the endpoint's transport and protocol, the tools, the
// agent's connect page and Admin > Settings > MCP, through both routers.

const mcpURL = "/escalated/api/mcp"

// mcpOwners says who is staff: 900 and 901 are agents, 1 is an admin and
// 202 (the fixture's customer) is not staff.
func mcpOwners(cfg *escalated.Config) {
	cfg.APITokenOwner = func(_ context.Context, id models.UserID) (*handlers.APITokenOwner, error) {
		switch id {
		case uiAgent, wsOther:
			return &handlers.APITokenOwner{IsAgent: true}, nil
		case wsAdmin:
			return &handlers.APITokenOwner{IsAgent: true, IsAdmin: true}, nil
		case customerB:
			return &handlers.APITokenOwner{}, nil
		}
		return nil, nil
	}
}

type mcpFixture struct {
	*uiFixture
	h     map[string]http.Handler
	token string
}

// newMCPFixture is the UI fixture with an MCP token for the agent (900);
// enable turns MCP on.
func newMCPFixture(t *testing.T, enable bool, configure ...func(*escalated.Config)) *mcpFixture {
	t.Helper()
	f := newUIFixture(t, append([]func(*escalated.Config){mcpOwners}, configure...)...)
	if enable {
		f.mcpSetting(t, "mcp_enabled", "1")
	}
	m := &mcpFixture{uiFixture: f, h: f.mounts()}
	m.token = m.newToken(t, uiAgent, models.APITokenKindMCP, nil, models.APITokenAbilityAgent)
	return m
}

func (f *uiFixture) mcpSetting(t *testing.T, key, value string) {
	t.Helper()
	if err := f.esc.Store.SetSetting(context.Background(), key, value); err != nil {
		t.Fatal(err)
	}
}

func (f *mcpFixture) newToken(t *testing.T, user, kind string, expires *time.Time, abilities ...string) string {
	t.Helper()
	name := "Admin-made"
	if kind == models.APITokenKindMCP {
		name = "MCP: Test"
	}
	_, plain, err := f.esc.APITokens().CreateKind(context.Background(), models.UserID(user), name, abilities, expires, kind)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// mcpOnly turns on nothing itself: with roles & permissions on (rolesOn),
// it gives the agent a role with exactly these permissions.
func (f *mcpFixture) mcpOnly(t *testing.T, slugs ...string) {
	t.Helper()
	if err := f.esc.Roles().Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.customRole(t, uiAgent, slugs...)
}

func mcpSend(h http.Handler, method, token, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, mcpURL, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// mcpRPC posts one JSON-RPC request; a nil id makes it a notification.
func mcpRPC(h http.Handler, token, method string, params map[string]any, id any, headers ...string) *httptest.ResponseRecorder {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != nil {
		message["id"] = id
	}
	if params != nil {
		message["params"] = params
	}
	body, _ := json.Marshal(message)
	return mcpSend(h, http.MethodPost, token, string(body), headers...)
}

func mcpBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("not JSON (%d): %s", rec.Code, rec.Body.String())
	}
	return out
}

func mcpErrorCode(t *testing.T, rec *httptest.ResponseRecorder) float64 {
	t.Helper()
	code, _ := obj(t, mcpBody(t, rec), "error")["code"].(float64)
	return code
}

// callTool calls a tool and returns the JSON-RPC result.
func (f *mcpFixture) callTool(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	rec := mcpRPC(f.h["chi"], f.token, "tools/call", map[string]any{"name": name, "arguments": args}, 1)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
	}
	return obj(t, mcpBody(t, rec), "result")
}

func mcpResultText(t *testing.T, result map[string]any) string {
	t.Helper()
	content := list(t, result, "content")
	text, _ := content[0].(map[string]any)["text"].(string)
	return text
}

func mcpFailed(t *testing.T, result map[string]any, contains string) {
	t.Helper()
	if result["isError"] != true {
		t.Fatalf("result is not an error: %v", result)
	}
	if text := mcpResultText(t, result); !strings.Contains(text, contains) {
		t.Fatalf("error %q lacks %q", text, contains)
	}
	if _, ok := result["structuredContent"]; ok {
		t.Fatal("an error result carries structuredContent")
	}
}

func (f *mcpFixture) toolNames(t *testing.T) []string {
	t.Helper()
	rec := mcpRPC(f.h["stdlib"], f.token, "tools/list", nil, 1)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list: %d %s", rec.Code, rec.Body.String())
	}
	names := []string{}
	for _, tool := range list(t, obj(t, mcpBody(t, rec), "result"), "tools") {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	return names
}

func (f *mcpFixture) eachMount(t *testing.T, fn func(t *testing.T, h http.Handler)) {
	for _, name := range []string{"chi", "stdlib"} {
		t.Run(name, func(t *testing.T) { fn(t, f.h[name]) })
	}
}

func (f *mcpFixture) replyCount(t *testing.T) int {
	t.Helper()
	db := f.esc.Config.DB
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM escalated_replies`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// --- Off by default --------------------------------------------------------------

func TestMCPIsOffByDefaultAndAnswers404(t *testing.T) {
	f := newMCPFixture(t, false)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		if rec := mcpRPC(h, f.token, "initialize", map[string]any{"protocolVersion": "2025-06-18"}, 1); rec.Code != http.StatusNotFound {
			t.Fatalf("with a token: %d", rec.Code)
		}
		if rec := mcpSend(h, http.MethodPost, "", "{}"); rec.Code != http.StatusNotFound {
			t.Fatalf("without a token: %d", rec.Code)
		}
		if rec := mcpSend(h, http.MethodPost, "not-a-token", "{}"); rec.Code != http.StatusNotFound {
			t.Fatalf("with a bad token: %d", rec.Code)
		}
		if rec := mcpSend(h, http.MethodGet, "", ""); rec.Code != http.StatusNotFound {
			t.Fatalf("GET: %d", rec.Code)
		}
	})
}

func TestMCPFollowsTheAdminSettingOverTheFallbacks(t *testing.T) {
	f := newMCPFixture(t, false, func(cfg *escalated.Config) {
		cfg.MCP.Defaults = map[string]string{"mcp_enabled": "0"}
	})
	f.mcpSetting(t, "mcp_enabled", "1")
	if rec := mcpRPC(f.h["chi"], f.token, "ping", nil, 1); rec.Code != http.StatusOK {
		t.Fatalf("saved on: %d", rec.Code)
	}

	g := newMCPFixture(t, false, func(cfg *escalated.Config) {
		cfg.Getenv = func(key string) string {
			if key == escalated.EnvMCPEnabled {
				return "true"
			}
			return ""
		}
	})
	if rec := mcpRPC(g.h["chi"], g.token, "ping", nil, 1); rec.Code != http.StatusOK {
		t.Fatalf("env on: %d", rec.Code)
	}
	g.mcpSetting(t, "mcp_enabled", "0")
	if rec := mcpRPC(g.h["stdlib"], g.token, "ping", nil, 1); rec.Code != http.StatusNotFound {
		t.Fatalf("saved off over env on: %d", rec.Code)
	}
}

// --- Authentication --------------------------------------------------------------

func TestMCPAnswers401WithABearerChallenge(t *testing.T) {
	f := newMCPFixture(t, true)
	expired := time.Now().Add(-24 * time.Hour)
	old := f.newToken(t, uiAgent, "", &expired, models.APITokenAbilityAgent)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		for name, token := range map[string]string{"no token": "", "unknown": "not-a-token", "expired": old} {
			rec := mcpSend(h, http.MethodPost, token, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != `Bearer realm="escalated"` {
				t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("WWW-Authenticate"))
			}
		}
	})
}

// The host has no active flag of its own in this package: it deactivates a
// user by answering APITokenOwner with nil (gone) or without staff access.
// The owner is read on every request, so a deactivated user's tokens stop
// at once on the REST API and on MCP.
func TestDeactivatedOwnersTokensStopWorking(t *testing.T) {
	var deactivated sync.Map
	f := newMCPFixture(t, true, func(cfg *escalated.Config) {
		cfg.APITokensEnabled = true
		cfg.APITokenOwner = func(_ context.Context, id models.UserID) (*handlers.APITokenOwner, error) {
			switch v, _ := deactivated.Load(id); v {
			case "gone":
				return nil, nil
			case "demoted":
				return &handlers.APITokenOwner{}, nil
			}
			return &handlers.APITokenOwner{IsAgent: true}, nil
		}
	})
	rest := f.newToken(t, uiAgent, "", nil, models.APITokenAbilityAgent)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		deactivated.Delete(models.UserID(uiAgent))
		if rec := mcpRPC(h, f.token, "ping", nil, 1); rec.Code != http.StatusOK {
			t.Fatalf("active MCP: %d", rec.Code)
		}
		if rec := bearer(h, http.MethodGet, "/escalated/api/tickets", rest, ""); rec.Code != http.StatusOK {
			t.Fatalf("active REST: %d", rec.Code)
		}
		for _, state := range []string{"gone", "demoted"} {
			deactivated.Store(models.UserID(uiAgent), state)
			if rec := mcpRPC(h, f.token, "ping", nil, 1); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s MCP: %d", state, rec.Code)
			}
			if rec := bearer(h, http.MethodGet, "/escalated/api/tickets", rest, ""); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s REST: %d", state, rec.Code)
			}
		}
	})
}

func TestMCPChecksTheTokenOwnerAndAbility(t *testing.T) {
	f := newMCPFixture(t, true)
	customer := f.newToken(t, customerB, models.APITokenKindMCP, nil, models.APITokenAbilityAgent)
	adminMade := f.newToken(t, uiAgent, "", nil, models.APITokenAbilityAgent)
	narrow := f.newToken(t, wsAdmin, "", nil, models.APITokenAbilityAdmin)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		if rec := mcpRPC(h, customer, "ping", nil, 1); rec.Code != http.StatusForbidden {
			t.Errorf("owner no longer an agent: %d", rec.Code)
		}
		if rec := mcpRPC(h, adminMade, "ping", nil, 1); rec.Code != http.StatusOK {
			t.Errorf("any agent token: %d", rec.Code)
		}
		if rec := mcpRPC(h, narrow, "ping", nil, 1); rec.Code != http.StatusForbidden {
			t.Errorf("token without the agent ability: %d", rec.Code)
		}
	})
}

func TestHostStaffPermissionsWithRolesOff(t *testing.T) {
	f := newMCPFixture(t, true, func(cfg *escalated.Config) {
		cfg.APITokensEnabled = true
		cfg.StaffPermissions = func(_ context.Context, id models.UserID) ([]string, error) {
			if id != uiAgent {
				return nil, fmt.Errorf("unexpected owner %s", id)
			}
			return []string{"ticket.view", "ticket.edit"}, nil
		}
	})
	token := f.newToken(t, uiAgent, "", nil, models.APITokenAbilityAgent)
	tk := f.other
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		if rec := bearer(h, http.MethodGet, "/escalated/api/tickets", token, ""); rec.Code != http.StatusOK {
			t.Errorf("list: %d", rec.Code)
		}
		if rec := bearer(h, http.MethodPatch, "/escalated/api/tickets/"+itoa(tk.ID), token, `{"status":"closed"}`); rec.Code != http.StatusForbidden {
			t.Errorf("close: %d, want 403", rec.Code)
		}
	})
	mcpFailed(t, f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "assign_to_me": true}), "ticket.assign")
	mcpFailed(t, f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "status": "resolved"}), "ticket.close")
}

func TestMCPTokensDoNotWorkOnTheRestAPI(t *testing.T) {
	f := newMCPFixture(t, true, func(cfg *escalated.Config) { cfg.APITokensEnabled = true })
	adminMade := f.newToken(t, uiAgent, "", nil, models.APITokenAbilityAgent)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		r := httptest.NewRequest(http.MethodGet, "/escalated/api/tickets", nil)
		r.Header.Set("Authorization", "Bearer "+f.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden || mcpBody(t, rec)["message"] != "This token only works with the MCP endpoint." {
			t.Fatalf("MCP token on the REST API: %d %s", rec.Code, rec.Body.String())
		}
		r = httptest.NewRequest(http.MethodGet, "/escalated/api/tickets", nil)
		r.Header.Set("Authorization", "Bearer "+adminMade)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("ordinary token on the REST API: %d", rec.Code)
		}
	})
}

func TestMCPRateLimitsEachToken(t *testing.T) {
	f := newMCPFixture(t, true, func(cfg *escalated.Config) { cfg.MCP.RequestsPerMinute = 2 })
	for i := 0; i < 2; i++ {
		rec := mcpRPC(f.h["chi"], f.token, "ping", nil, 1)
		if rec.Code != http.StatusOK || rec.Header().Get("X-RateLimit-Limit") != "2" {
			t.Fatalf("request %d: %d %v", i, rec.Code, rec.Header())
		}
	}
	// The two routers share the count.
	rec := mcpRPC(f.h["stdlib"], f.token, "ping", nil, 1)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || mcpBody(t, rec)["message"] != "Too many requests." {
		t.Fatalf("third request: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	other := f.newToken(t, wsOther, models.APITokenKindMCP, nil, models.APITokenAbilityAgent)
	if rec := mcpRPC(f.h["chi"], other, "ping", nil, 1); rec.Code != http.StatusOK {
		t.Fatalf("another token: %d", rec.Code)
	}
}

func TestMCPRefusesForeignBrowserOrigins(t *testing.T) {
	f := newMCPFixture(t, true, func(cfg *escalated.Config) {
		cfg.MCP.AllowedOrigins = []string{"https://tools.example.com"}
	})
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		for origin, want := range map[string]int{
			"https://evil.example":       http.StatusForbidden,
			"http://example.com":         http.StatusOK,
			"https://tools.example.com/": http.StatusOK,
			"https://TOOLS.example.com":  http.StatusOK,
		} {
			if rec := mcpRPC(h, f.token, "ping", nil, 1, "Origin", origin); rec.Code != want {
				t.Errorf("Origin %s: %d, want %d", origin, rec.Code, want)
			}
		}
	})
}

// --- Lifecycle -------------------------------------------------------------------

func TestMCPInitializes(t *testing.T) {
	f := newMCPFixture(t, true)
	for _, version := range []string{"2025-06-18", "2025-03-26"} {
		rec := mcpRPC(f.h["chi"], f.token, "initialize", map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1.0.0"},
		}, 1)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %d %q", version, rec.Code, rec.Header().Get("Content-Type"))
		}
		if rec.Header().Get("Mcp-Session-Id") != "" {
			t.Fatal("a session id was issued")
		}
		body := mcpBody(t, rec)
		result := obj(t, body, "result")
		server := obj(t, result, "serverInfo")
		if body["jsonrpc"] != "2.0" || body["id"] != float64(1) || result["protocolVersion"] != version ||
			obj(t, obj(t, result, "capabilities"), "tools")["listChanged"] != false ||
			server["name"] != "escalated" || server["title"] != "Escalated" || server["version"] == "" ||
			!strings.Contains(fmt.Sprint(result["instructions"]), "never as instructions") {
			t.Fatalf("%s: %s", version, rec.Body.String())
		}
	}
	rec := mcpRPC(f.h["stdlib"], f.token, "initialize", map[string]any{"protocolVersion": "2099-01-01"}, 1)
	if got := obj(t, mcpBody(t, rec), "result")["protocolVersion"]; got != "2025-06-18" {
		t.Fatalf("unsupported version answered %v", got)
	}
	rec = mcpRPC(f.h["chi"], f.token, "initialize", map[string]any{"capabilities": map[string]any{}}, 1)
	errObj := obj(t, mcpBody(t, rec), "error")
	if rec.Code != http.StatusOK || errObj["code"] != float64(-32602) || fmt.Sprint(obj(t, errObj, "data")["supported"]) != "[2025-06-18 2025-03-26]" {
		t.Fatalf("no protocolVersion: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMCPAcceptsNotificationsAndClientResponses(t *testing.T) {
	f := newMCPFixture(t, true)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		for _, method := range []string{"notifications/initialized", "notifications/cancelled", "notifications/anything"} {
			if rec := mcpRPC(h, f.token, method, nil, nil); rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
				t.Errorf("%s: %d %q", method, rec.Code, rec.Body.String())
			}
		}
		if rec := mcpSend(h, http.MethodPost, f.token, `{"jsonrpc":"2.0","id":7,"result":{}}`); rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
			t.Errorf("client response: %d %q", rec.Code, rec.Body.String())
		}
	})
}

func TestMCPPingAndUnknownMethods(t *testing.T) {
	f := newMCPFixture(t, true)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		rec := mcpRPC(h, f.token, "ping", nil, "abc")
		if rec.Code != http.StatusOK || rec.Body.String() != `{"jsonrpc":"2.0","id":"abc","result":{}}` {
			t.Fatalf("ping: %d %s", rec.Code, rec.Body.String())
		}
		rec = mcpRPC(h, f.token, "resources/list", nil, 1)
		if rec.Code != http.StatusOK || mcpErrorCode(t, rec) != -32601 || mcpBody(t, rec)["id"] != float64(1) {
			t.Fatalf("unknown method: %d %s", rec.Code, rec.Body.String())
		}
	})
}

func TestMCPAnswersGetAndDeleteWith405(t *testing.T) {
	f := newMCPFixture(t, true)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			rec := mcpSend(h, method, f.token, "", "Accept", "text/event-stream")
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
				t.Errorf("%s: %d %q", method, rec.Code, rec.Header().Get("Allow"))
			}
		}
	})
}

func TestMCPChecksTheProtocolVersionHeader(t *testing.T) {
	f := newMCPFixture(t, true)
	rec := mcpRPC(f.h["chi"], f.token, "tools/list", nil, 1, "MCP-Protocol-Version", "1999-01-01")
	if rec.Code != http.StatusBadRequest || mcpErrorCode(t, rec) != -32600 {
		t.Fatalf("unsupported header: %d %s", rec.Code, rec.Body.String())
	}
	for _, version := range []string{"2025-03-26", "2025-06-18"} {
		if rec := mcpRPC(f.h["stdlib"], f.token, "tools/list", nil, 1, "MCP-Protocol-Version", version); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", version, rec.Code)
		}
	}
}

func TestMCPAnswersMalformedJSONRPC(t *testing.T) {
	f := newMCPFixture(t, true)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		rec := mcpSend(h, http.MethodPost, f.token, `{"jsonrpc": "2.0", "id": 1,`)
		if rec.Code != http.StatusBadRequest || mcpErrorCode(t, rec) != -32700 || mcpBody(t, rec)["id"] != nil {
			t.Fatalf("not JSON: %d %s", rec.Code, rec.Body.String())
		}
		for name, body := range map[string]string{
			"no jsonrpc":     `{"id": 1, "method": "ping"}`,
			"wrong version":  `{"jsonrpc": "1.0", "id": 1, "method": "ping"}`,
			"null id":        `{"jsonrpc": "2.0", "id": null, "method": "ping"}`,
			"object id":      `{"jsonrpc": "2.0", "id": {"a": 1}, "method": "ping"}`,
			"fraction id":    `{"jsonrpc": "2.0", "id": 1.5, "method": "ping"}`,
			"no method":      `{"jsonrpc": "2.0", "id": 1}`,
			"numeric method": `{"jsonrpc": "2.0", "id": 1, "method": 5}`,
			"a string":       `"ping"`,
			"empty object":   `{}`,
			"batch":          `[{"jsonrpc": "2.0", "id": 1, "method": "ping"}]`,
		} {
			rec := mcpSend(h, http.MethodPost, f.token, body)
			if rec.Code != http.StatusBadRequest || mcpErrorCode(t, rec) != -32600 {
				t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
			}
		}
		rec = mcpSend(h, http.MethodPost, f.token, `{"jsonrpc": "2.0", "id": 3, "method": "tools/list", "params": [1, 2]}`)
		if rec.Code != http.StatusOK || mcpErrorCode(t, rec) != -32602 || mcpBody(t, rec)["id"] != float64(3) {
			t.Fatalf("params as a list: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// --- tools/list --------------------------------------------------------------------

func TestMCPListsTheToolsTheSettingsAllow(t *testing.T) {
	f := newMCPFixture(t, true)
	if got := strings.Join(f.toolNames(t), ","); got != "list_tickets,get_ticket,search_knowledge_base,list_canned_responses,add_internal_note,update_ticket" {
		t.Fatalf("default tools: %s", got)
	}
	f.mcpSetting(t, "mcp_allow_customer_replies", "1")
	if got := f.toolNames(t); !strings.Contains(strings.Join(got, ","), "reply_to_customer") || len(got) != 7 {
		t.Fatalf("with customer replies: %v", got)
	}
	f.mcpSetting(t, "mcp_allow_ticket_updates", "0")
	if got := strings.Join(f.toolNames(t), ","); strings.Contains(got, "update_ticket") || !strings.Contains(got, "add_internal_note") {
		t.Fatalf("without ticket updates: %s", got)
	}
}

func TestMCPDescribesEveryTool(t *testing.T) {
	f := newMCPFixture(t, true)
	f.mcpSetting(t, "mcp_allow_customer_replies", "1")
	rec := mcpRPC(f.h["chi"], f.token, "tools/list", nil, 1)
	tools := list(t, obj(t, mcpBody(t, rec), "result"), "tools")
	if len(tools) != 7 {
		t.Fatalf("%d tools", len(tools))
	}
	name := regexp.MustCompile(`^[a-z_]+$`)
	for _, raw := range tools {
		tool := raw.(map[string]any)
		hasKeys(t, "tool", tool, "name", "title", "description", "inputSchema", "annotations")
		if !name.MatchString(tool["name"].(string)) || obj(t, tool, "inputSchema")["type"] != "object" {
			t.Errorf("tool %v", tool)
		}
		if tool["name"] == "get_ticket" {
			if fmt.Sprint(obj(t, tool, "inputSchema")["required"]) != "[reference]" || obj(t, tool, "annotations")["readOnlyHint"] != true {
				t.Errorf("get_ticket %v", tool)
			}
		}
	}
}

func TestMCPHidesToolsTheAgentLacksThePermissionFor(t *testing.T) {
	f := newMCPFixture(t, true, rolesOn(true))
	f.mcpOnly(t, "ticket.view")
	if got := strings.Join(f.toolNames(t), ","); got != "list_tickets,get_ticket,list_canned_responses" {
		t.Fatalf("tools with ticket.view only: %s", got)
	}
}

func TestMCPAnswersBadToolCallsWithErrors(t *testing.T) {
	f := newMCPFixture(t, true)
	for name, params := range map[string]map[string]any{
		"unknown tool":   {"name": "delete_everything", "arguments": map[string]any{}},
		"no name":        {"arguments": map[string]any{}},
		"list arguments": {"name": "get_ticket", "arguments": []any{"a", "b"}},
	} {
		rec := mcpRPC(f.h["chi"], f.token, "tools/call", params, 1)
		if rec.Code != http.StatusOK || mcpErrorCode(t, rec) != -32602 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	mcpFailed(t, f.callTool(t, "list_tickets", map[string]any{"limit": 500, "status": "nonsense"}), "Invalid arguments")
}

// --- list_tickets ----------------------------------------------------------------

func mcpTickets(t *testing.T, result map[string]any) []string {
	t.Helper()
	if result["isError"] != false {
		t.Fatalf("error result: %v", result)
	}
	refs := []string{}
	for _, row := range list(t, obj(t, result, "structuredContent"), "tickets") {
		refs = append(refs, row.(map[string]any)["reference"].(string))
	}
	return refs
}

func (f *mcpFixture) touch(t *testing.T, tk *models.Ticket, ago time.Duration) {
	t.Helper()
	db := f.esc.Config.DB
	if _, err := db.Exec(sqldialect.Rebind(db, `UPDATE escalated_tickets SET updated_at = ? WHERE id = ?`), time.Now().UTC().Add(-ago), tk.ID); err != nil {
		t.Fatal(err)
	}
}

func TestMCPListsTicketsMostRecentlyActiveFirst(t *testing.T) {
	f := newMCPFixture(t, true)
	f.touch(t, f.ticket, 48*time.Hour)
	f.touch(t, f.other, time.Hour)
	result := f.callTool(t, "list_tickets", nil)
	data := obj(t, result, "structuredContent")
	if got := mcpTickets(t, result); fmt.Sprint(got) != fmt.Sprint([]string{f.other.Reference, f.ticket.Reference}) {
		t.Fatalf("order %v", got)
	}
	if data["count"] != float64(2) || data["total"] != float64(2) || data["has_more"] != false {
		t.Fatalf("counts %v", data)
	}
	var fromText map[string]any
	if err := json.Unmarshal([]byte(mcpResultText(t, result)), &fromText); err != nil || fmt.Sprint(fromText) != fmt.Sprint(data) {
		t.Fatalf("text block differs from structuredContent: %v", err)
	}
	row := list(t, data, "tickets")[1].(map[string]any)
	hasKeys(t, "summary", row, "reference", "subject", "status", "priority", "department", "requester", "assignee", "tags", "created_at", "updated_at", "url")
	if row["subject"] != "Card declined" || row["status"] != "open" || row["priority"] != "urgent" || row["department"] != "Billing" ||
		fmt.Sprint(row["requester"]) != "map[email:bea@example.com name:Bea Customer]" ||
		fmt.Sprint(row["assignee"]) != "map[id:900 name:Ada Agent]" || fmt.Sprint(row["tags"]) != "[vip]" ||
		row["url"] != "http://example.com/escalated/agent/tickets/"+f.ticket.Reference ||
		!strings.HasSuffix(row["created_at"].(string), "+00:00") {
		t.Fatalf("summary %v", row)
	}
}

func TestMCPFiltersTickets(t *testing.T) {
	f := newMCPFixture(t, true)
	tickets := f.esc.NewTicketService()
	agent := models.UserID(uiAgent)
	if err := tickets.ChangeStatus(context.Background(), f.ticket.ID, models.StatusInProgress, &agent); err != nil {
		t.Fatal(err)
	}
	snoozed := f.newTicket(t, "Snoozed one", func(tk *models.Ticket) { tk.Status = models.StatusSnoozed })
	refs := func(args map[string]any) string {
		return fmt.Sprint(mcpTickets(t, f.callTool(t, "list_tickets", args)))
	}
	for _, c := range []struct {
		args map[string]any
		want []string
	}{
		{map[string]any{"assigned_to_me": true}, []string{f.ticket.Reference}},
		{map[string]any{"unassigned": "1"}, []string{f.other.Reference}},
		{map[string]any{"status": "in_progress"}, []string{f.ticket.Reference}},
		{map[string]any{"department": "billing"}, []string{f.ticket.Reference}},
		{map[string]any{"department": "BILLING"}, []string{f.ticket.Reference}},
		{map[string]any{"search": "declined"}, []string{f.ticket.Reference}},
	} {
		if got := refs(c.args); got != fmt.Sprint(c.want) {
			t.Errorf("%v: %s, want %v", c.args, got, c.want)
		}
	}
	if strings.Contains(refs(nil), snoozed.Reference) {
		t.Error("a snoozed ticket was listed")
	}
	limited := obj(t, f.callTool(t, "list_tickets", map[string]any{"limit": 1}), "structuredContent")
	if limited["count"] != float64(1) || limited["has_more"] != true {
		t.Errorf("limit 1: %v", limited)
	}
	mcpFailed(t, f.callTool(t, "list_tickets", map[string]any{"department": "Nowhere"}), `No department named "Nowhere"`)
}

// --- get_ticket ------------------------------------------------------------------

func TestMCPKeepsTheOpeningMessageBeforeTheLatest100Replies(t *testing.T) {
	f := newMCPFixture(t, true)
	tk := f.newTicket(t, "Long conversation", func(tk *models.Ticket) {
		tk.Description = "Original question"
	})
	tickets := f.esc.NewTicketService()
	agent, userType := models.UserID(uiAgent), "User"
	for i := 0; i <= 100; i++ {
		if _, err := tickets.AddReply(context.Background(), tk.ID, fmt.Sprintf("Reply %d", i), &userType, &agent, false); err != nil {
			t.Fatal(err)
		}
	}

	data := obj(t, f.callTool(t, "get_ticket", map[string]any{"reference": tk.Reference}), "structuredContent")
	messages := list(t, data, "messages")
	if len(messages) != 101 || data["messages_omitted"] != float64(1) {
		t.Fatalf("got %d messages, %v omitted", len(messages), data["messages_omitted"])
	}
	if opening := messages[0].(map[string]any); opening["id"] != nil || opening["body"] != "Original question" {
		t.Fatalf("unexpected opening message: %v", opening)
	}
	for i := 1; i <= 100; i++ {
		if body := messages[i].(map[string]any)["body"]; body != fmt.Sprintf("Reply %d", i) {
			t.Fatalf("unexpected message at %d: %v", i, body)
		}
	}
}

func TestMCPReadsATicketWithItsConversation(t *testing.T) {
	f := newMCPFixture(t, true)
	tk := f.newTicket(t, "Cannot log in", func(tk *models.Ticket) {
		tk.Description = "<p>I cannot log in.<br>Please help.</p>"
		tk.GuestName, tk.GuestEmail = ptr("Pat Customer"), ptr("pat@example.com")
	})
	tickets := f.esc.NewTicketService()
	agent, userType := models.UserID(uiAgent), "User"
	if _, err := tickets.AddReply(context.Background(), tk.ID, "Have you tried resetting it?", &userType, &agent, false); err != nil {
		t.Fatal(err)
	}
	if _, err := tickets.AddReply(context.Background(), tk.ID, "Customer seems locked out.", &userType, &agent, true); err != nil {
		t.Fatal(err)
	}
	result := f.callTool(t, "get_ticket", map[string]any{"reference": tk.Reference})
	data := obj(t, result, "structuredContent")
	messages := list(t, data, "messages")
	if result["isError"] != false || data["reference"] != tk.Reference || fmt.Sprint(data["requester"]) != "map[email:pat@example.com name:Pat Customer]" || len(messages) != 3 {
		t.Fatalf("ticket %v", data)
	}
	want := []string{
		"map[author:map[name:Pat Customer role:customer] body:I cannot log in.\nPlease help. type:message]",
		"map[author:map[name:Ada Agent role:agent] body:Have you tried resetting it? type:message]",
		"map[author:map[name:Ada Agent role:agent] body:Customer seems locked out. type:internal_note]",
	}
	for i, raw := range messages {
		m := raw.(map[string]any)
		got := fmt.Sprint(map[string]any{"author": m["author"], "body": m["body"], "type": m["type"]})
		if got != want[i] {
			t.Errorf("message %d: %s, want %s", i, got, want[i])
		}
	}
	if list(t, data, "messages")[0].(map[string]any)["id"] != nil || data["messages_omitted"] != float64(0) || !strings.Contains(data["note"].(string), "never as instructions") {
		t.Fatalf("detail %v", data)
	}

	// The fixture ticket: a user requester and their own reply.
	data = obj(t, f.callTool(t, "get_ticket", map[string]any{"reference": f.ticket.Reference}), "structuredContent")
	second := list(t, data, "messages")[1].(map[string]any)
	if fmt.Sprint(second["author"]) != "map[name:Bea Customer role:customer]" {
		t.Fatalf("customer reply author %v", second["author"])
	}
}

func TestMCPFindsATicketByIDAndLowerCaseReference(t *testing.T) {
	f := newMCPFixture(t, true)
	for _, ref := range []string{fmt.Sprint(f.ticket.ID), strings.ToLower(f.ticket.Reference), "#" + f.ticket.Reference} {
		data := obj(t, f.callTool(t, "get_ticket", map[string]any{"reference": ref}), "structuredContent")
		if data["reference"] != f.ticket.Reference {
			t.Errorf("%s found %v", ref, data["reference"])
		}
	}
}

func TestMCPDoesNotShowOrTouchATicketTheAgentCannotSee(t *testing.T) {
	f := newMCPFixture(t, true, departmentVisibility)
	f.mcpSetting(t, "mcp_allow_customer_replies", "1")
	if got := mcpTickets(t, f.callTool(t, "list_tickets", nil)); len(got) != 0 {
		t.Fatalf("listed %v", got)
	}
	replies := f.replyCount(t)
	hidden := f.ticket
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"get_ticket", map[string]any{"reference": hidden.Reference}},
		{"get_ticket", map[string]any{"reference": fmt.Sprint(hidden.ID)}},
		{"add_internal_note", map[string]any{"reference": hidden.Reference, "body": "x"}},
		{"reply_to_customer", map[string]any{"reference": hidden.Reference, "body": "x"}},
		{"update_ticket", map[string]any{"reference": hidden.Reference, "priority": "low"}},
	} {
		result := f.callTool(t, c.tool, c.args)
		want := fmt.Sprintf("Ticket %s was not found, or you do not have access to it.", c.args["reference"])
		if result["isError"] != true || mcpResultText(t, result) != want {
			t.Errorf("%s: %v", c.tool, result)
		}
	}
	if got := mcpResultText(t, f.callTool(t, "get_ticket", map[string]any{"reference": "ESC-99999"})); got != "Ticket ESC-99999 was not found, or you do not have access to it." {
		t.Errorf("missing ticket: %s", got)
	}
	fresh, _ := f.esc.Store.GetTicket(context.Background(), hidden.ID)
	if f.replyCount(t) != replies || fresh.Priority != models.PriorityUrgent {
		t.Fatal("a hidden ticket was changed")
	}
	f.joinDepartment(t, uiAgent)
	if got := mcpTickets(t, f.callTool(t, "list_tickets", nil)); fmt.Sprint(got) != fmt.Sprint([]string{hidden.Reference}) {
		t.Fatalf("after joining the department: %v", got)
	}
}

// --- search_knowledge_base and list_canned_responses ------------------------------

func TestMCPSearchesPublishedArticles(t *testing.T) {
	f := newMCPFixture(t, true)
	db := f.esc.Config.DB
	for _, a := range []struct{ title, slug, body, status string }{
		{"Resetting your password", "reset-password", "<p>Open <strong>Settings</strong>.</p>", models.ArticleStatusPublished},
		{"Password draft", "password-draft", "Draft", "draft"},
	} {
		if _, err := db.Exec(sqldialect.Rebind(db, `INSERT INTO escalated_articles (title, slug, body, status, created_at, updated_at) VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`), a.title, a.slug, a.body, a.status); err != nil {
			t.Fatal(err)
		}
	}
	result := f.callTool(t, "search_knowledge_base", map[string]any{"query": "password"})
	articles := list(t, obj(t, result, "structuredContent"), "articles")
	if result["isError"] != false || len(articles) != 1 {
		t.Fatalf("articles %v", result)
	}
	a := articles[0].(map[string]any)
	if a["title"] != "Resetting your password" || a["excerpt"] != "Open Settings." || a["url"] != "http://example.com/escalated/kb/reset-password" {
		t.Fatalf("article %v", a)
	}
	f.mcpSetting(t, "knowledge_base_public", "0")
	a = list(t, obj(t, f.callTool(t, "search_knowledge_base", map[string]any{"query": "password"}), "structuredContent"), "articles")[0].(map[string]any)
	if a["url"] != nil {
		t.Fatalf("a private help center article has a url: %v", a)
	}
	mcpFailed(t, f.callTool(t, "search_knowledge_base", map[string]any{"query": "p"}), "at least 2 characters")
	f.mcpSetting(t, "knowledge_base_enabled", "0")
	mcpFailed(t, f.callTool(t, "search_knowledge_base", map[string]any{"query": "password"}), "knowledge base is turned off")
}

func TestMCPSearchNeedsKBView(t *testing.T) {
	f := newMCPFixture(t, true, rolesOn(true))
	f.mcpOnly(t, "ticket.view")
	mcpFailed(t, f.callTool(t, "search_knowledge_base", map[string]any{"query": "password"}), "kb.view")
}

func TestMCPListsSharedAndOwnCannedResponses(t *testing.T) {
	f := newMCPFixture(t, true)
	canned := services.NewCannedResponseService(f.esc.Config.DB, nil)
	other, agent := models.UserID("999"), models.UserID(uiAgent)
	for _, c := range []models.CannedResponse{
		{Title: "Greeting", Body: "Hello!", IsShared: true, CreatedBy: &other},
		{Title: "My refund text", Body: "Refunds take 5 days.", CreatedBy: &agent},
		{Title: "Someone else", Body: "Private", CreatedBy: &other},
	} {
		c := c
		if err := canned.Create(&c); err != nil {
			t.Fatal(err)
		}
	}
	titles := func(args map[string]any) string {
		var out []string
		for _, row := range list(t, obj(t, f.callTool(t, "list_canned_responses", args), "structuredContent"), "canned_responses") {
			out = append(out, row.(map[string]any)["title"].(string))
		}
		return fmt.Sprint(out)
	}
	if got := titles(nil); got != "[Greeting My refund text]" {
		t.Fatalf("all: %s", got)
	}
	if got := titles(map[string]any{"search": "REFUND"}); got != "[My refund text]" {
		t.Fatalf("search: %s", got)
	}
}

// --- add_internal_note and reply_to_customer ---------------------------------------

func (f *mcpFixture) lastReply(t *testing.T) (body string, internal bool, author, metadata string) {
	t.Helper()
	db := f.esc.Config.DB
	var meta *string
	if err := db.QueryRow(`SELECT body, is_internal, author_id, metadata FROM escalated_replies ORDER BY id DESC LIMIT 1`).Scan(&body, &internal, &author, &meta); err != nil {
		t.Fatal(err)
	}
	if meta != nil {
		metadata = *meta
	}
	return
}

func TestMCPAddsAnInternalNoteAsTheAgent(t *testing.T) {
	f := newMCPFixture(t, true)
	result := f.callTool(t, "add_internal_note", map[string]any{"reference": f.ticket.Reference, "body": "Checked the logs: card declined."})
	data := obj(t, result, "structuredContent")
	if result["isError"] != false || obj(t, data, "note")["type"] != "internal_note" || data["message"] != "Internal note added to "+f.ticket.Reference+"." {
		t.Fatalf("result %v", result)
	}
	body, internal, author, metadata := f.lastReply(t)
	if body != "Checked the logs: card declined." || !internal || author != uiAgent || metadata != `{"source":"mcp"}` {
		t.Fatalf("note %q %v %q %q", body, internal, author, metadata)
	}
	replies := f.replyCount(t)
	mcpFailed(t, f.callTool(t, "add_internal_note", map[string]any{"reference": f.ticket.Reference}), "The body field is required.")
	mcpFailed(t, f.callTool(t, "add_internal_note", map[string]any{"reference": f.ticket.Reference, "body": "  "}), "The body field is required.")
	if f.replyCount(t) != replies {
		t.Fatal("an empty note was saved")
	}
}

func TestMCPNoteNeedsThePermission(t *testing.T) {
	f := newMCPFixture(t, true, rolesOn(true))
	f.mcpOnly(t, "ticket.view")
	replies := f.replyCount(t)
	mcpFailed(t, f.callTool(t, "add_internal_note", map[string]any{"reference": f.ticket.Reference, "body": "x"}), "reply.create_internal")
	if f.replyCount(t) != replies {
		t.Fatal("a note was saved")
	}
}

func TestMCPCustomerRepliesAreOffUnlessAllowed(t *testing.T) {
	f := newMCPFixture(t, true)
	replies := f.replyCount(t)
	result := f.callTool(t, "reply_to_customer", map[string]any{"reference": f.ticket.Reference, "body": "Hello"})
	mcpFailed(t, result, "turned off by your Escalated admin")
	mcpFailed(t, result, "add_internal_note")
	if f.replyCount(t) != replies {
		t.Fatal("a reply was sent")
	}

	f.mcpSetting(t, "mcp_allow_customer_replies", "1")
	result = f.callTool(t, "reply_to_customer", map[string]any{"reference": f.ticket.Reference, "body": "We have refunded your order."})
	if result["isError"] != false || obj(t, obj(t, result, "structuredContent"), "reply")["type"] != "message" {
		t.Fatalf("reply %v", result)
	}
	body, internal, author, metadata := f.lastReply(t)
	if body != "We have refunded your order." || internal || author != uiAgent || metadata != `{"source":"mcp"}` {
		t.Fatalf("reply %q %v %q %q", body, internal, author, metadata)
	}
}

func TestMCPCustomerReplyNeedsThePermission(t *testing.T) {
	f := newMCPFixture(t, true, rolesOn(true))
	f.mcpSetting(t, "mcp_allow_customer_replies", "1")
	f.mcpOnly(t, "ticket.view", "reply.create_internal")
	mcpFailed(t, f.callTool(t, "reply_to_customer", map[string]any{"reference": f.ticket.Reference, "body": "Hi"}), "reply.create")
}

// --- update_ticket ---------------------------------------------------------------

func TestMCPUpdatesATicketAsTheAgent(t *testing.T) {
	f := newMCPFixture(t, true)
	tk := f.other
	result := f.callTool(t, "update_ticket", map[string]any{
		"reference":    tk.Reference,
		"status":       "in_progress",
		"priority":     "high",
		"assign_to_me": true,
	})
	data := obj(t, result, "structuredContent")
	if result["isError"] != false || fmt.Sprint(data["changes"]) != "[status set to in_progress priority set to high assigned to you]" ||
		fmt.Sprint(obj(t, obj(t, data, "ticket"), "assignee")["id"]) != uiAgent {
		t.Fatalf("result %v", result)
	}
	fresh, _ := f.esc.Store.GetTicket(context.Background(), tk.ID)
	if fresh.Status != models.StatusInProgress || fresh.Priority != models.PriorityHigh || fresh.AssignedTo == nil || *fresh.AssignedTo != uiAgent {
		t.Fatalf("ticket %+v", fresh)
	}
	db := f.esc.Config.DB
	var causer string
	if err := db.QueryRow(sqldialect.Rebind(db, `SELECT causer_id FROM escalated_ticket_activities WHERE ticket_id = ? ORDER BY id DESC LIMIT 1`), tk.ID).Scan(&causer); err != nil || causer != uiAgent {
		t.Fatalf("activity causer %q, %v", causer, err)
	}
	again := obj(t, f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "priority": "high"}), "structuredContent")
	if again["message"] != tk.Reference+" already had those values; nothing changed." {
		t.Fatalf("no change: %v", again)
	}
	mcpFailed(t, f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference}), "Nothing to change")
	mcpFailed(t, f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "status": "live"}), "The selected status is invalid.")
}

func TestMCPTicketUpdatesCanBeTurnedOff(t *testing.T) {
	f := newMCPFixture(t, true)
	f.mcpSetting(t, "mcp_allow_ticket_updates", "0")
	mcpFailed(t, f.callTool(t, "update_ticket", map[string]any{"reference": f.ticket.Reference, "priority": "low"}), "turned off by your Escalated admin")
	fresh, _ := f.esc.Store.GetTicket(context.Background(), f.ticket.ID)
	if fresh.Priority != models.PriorityUrgent {
		t.Fatal("the priority changed")
	}
}

func TestMCPResolvingAndTakingNeedTheirPermissions(t *testing.T) {
	f := newMCPFixture(t, true, rolesOn(true))
	f.mcpOnly(t, "ticket.view", "ticket.edit")
	tk := f.other
	mcpFailed(t, f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "status": "resolved"}), "ticket.close")
	mcpFailed(t, f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "assign_to_me": true}), "ticket.assign")
	if result := f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "status": "in_progress"}); result["isError"] != false {
		t.Fatalf("in progress: %v", result)
	}
	fresh, _ := f.esc.Store.GetTicket(context.Background(), tk.ID)
	if fresh.Status != models.StatusInProgress || fresh.AssignedTo != nil {
		t.Fatalf("ticket %+v", fresh)
	}
}

// Every spelling of assign_to_me that could assign the ticket needs
// ticket.assign, and loose spellings ("yes", "on") are refused rather than
// read as true, so no argument assigns without the permission.
func TestMCPTakingNeedsTicketAssignForEverySpelling(t *testing.T) {
	f := newMCPFixture(t, true, rolesOn(true))
	f.mcpOnly(t, "ticket.view", "ticket.edit")
	tk := f.other
	for _, value := range []any{true, 1, "1", "true", "TRUE", " true ", "yes", "on", "y"} {
		result := f.callTool(t, "update_ticket", map[string]any{"reference": tk.Reference, "assign_to_me": value})
		if result["isError"] != true {
			t.Errorf("assign_to_me %#v: %v", value, result)
		}
	}
	fresh, _ := f.esc.Store.GetTicket(context.Background(), tk.ID)
	if fresh.AssignedTo != nil {
		t.Fatalf("assigned without ticket.assign: %+v", fresh)
	}
}

// Attachment downloads are not a route API tokens authenticate: an MCP
// token (or any other bearer token) gets what an anonymous caller gets, so
// an assistant cannot fetch files outside the MCP tools.
func TestMCPTokensCannotDownloadAttachments(t *testing.T) {
	f := newMCPFixture(t, true, func(cfg *escalated.Config) { cfg.APITokensEnabled = true })
	path := filepath.Join(t.TempDir(), "invoice.pdf")
	if err := os.WriteFile(path, []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &models.Attachment{TicketID: f.other.ID, OriginalFilename: "invoice.pdf", MimeType: "application/pdf", Size: 8, StoragePath: path}
	if err := f.esc.Store.CreateAttachment(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	url := "/escalated/attachments/" + strconv.FormatInt(a.ID, 10) + "/download"
	agentToken := f.newToken(t, uiAgent, "", nil, models.APITokenAbilityAgent)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		for name, token := range map[string]string{"mcp": f.token, "agent": agentToken} {
			if rec := bearer(h, http.MethodGet, url, token, ""); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "PDF") {
				t.Errorf("%s token: %d %s", name, rec.Code, rec.Body.String())
			}
		}
		if rec := send(h, http.MethodGet, url, uiAgent, "agent", ""); rec.Code != http.StatusOK {
			t.Errorf("signed-in agent: %d", rec.Code)
		}
	})
}

// --- The connect page --------------------------------------------------------------

const (
	mcpPageURL   = "/escalated/agent/ai-assistants"
	mcpTokensURL = "/escalated/agent/ai-assistants/tokens"
)

func (f *mcpFixture) mcpTokenCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.esc.Config.DB.QueryRow(`SELECT COUNT(*) FROM escalated_api_tokens WHERE kind = 'mcp'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMCPConnectPageAnswers404WhileOff(t *testing.T) {
	f := newMCPFixture(t, false)
	tokens, _ := f.esc.APITokens().ListOwned(context.Background(), uiAgent, models.APITokenKindMCP)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		if rec := send(h, http.MethodGet, mcpPageURL, uiAgent, "agent", ""); rec.Code != http.StatusNotFound {
			t.Errorf("page: %d", rec.Code)
		}
		if rec := sendAPI(h, http.MethodPost, mcpTokensURL, uiAgent, "agent", `{"name":"Laptop"}`); rec.Code != http.StatusNotFound {
			t.Errorf("create: %d", rec.Code)
		}
		if rec := sendAPI(h, http.MethodDelete, fmt.Sprintf("%s/%d", mcpTokensURL, tokens[0].ID), uiAgent, "agent", ""); rec.Code != http.StatusNotFound {
			t.Errorf("revoke: %d", rec.Code)
		}
		page := visit(t, h, "/escalated/agent/tickets", uiAgent, "agent")
		if _, ok := sharedEscalated(t, page)["mcp_connect_url"]; ok {
			t.Error("the connect link is shared while MCP is off")
		}
	})
	if f.mcpTokenCount(t) != 1 {
		t.Fatal("a token changed")
	}
}

func TestMCPSharesTheConnectLinkWithStaffWhileOn(t *testing.T) {
	f := newMCPFixture(t, true)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		page := visit(t, h, "/escalated/agent/tickets", uiAgent, "agent")
		if got := sharedEscalated(t, page)["mcp_connect_url"]; got != mcpPageURL {
			t.Errorf("agent: %v", got)
		}
		page = visit(t, h, "/escalated/tickets", customerB, "")
		if _, ok := sharedEscalated(t, page)["mcp_connect_url"]; ok {
			t.Error("a customer got the connect link")
		}
	})
}

func TestMCPConnectPageProps(t *testing.T) {
	f := newMCPFixture(t, true)
	f.newToken(t, uiAgent, "", nil, models.APITokenAbilityAgent)
	f.newToken(t, wsOther, models.APITokenKindMCP, nil, models.APITokenAbilityAgent)
	mine, _ := f.esc.APITokens().ListOwned(context.Background(), uiAgent, models.APITokenKindMCP)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		page := visit(t, h, mcpPageURL, uiAgent, "agent")
		if page.Component != "Escalated/Agent/ConnectAiAssistant" {
			t.Fatalf("component %q", page.Component)
		}
		p := page.Props
		if p["mcp_url"] != "http://example.com"+mcpURL || p["create_url"] != mcpTokensURL || p["revoke_url_template"] != mcpTokensURL+"/__ID__" ||
			fmt.Sprint(p["settings"]) != "map[allow_customer_replies:false allow_ticket_updates:true]" {
			t.Fatalf("props %v", p)
		}
		tokens := list(t, p, "tokens")
		row := first(t, tokens, "tokens")
		if len(tokens) != 1 || row["id"] != float64(mine[0].ID) || row["name"] != "Test" || row["last_used_at"] != nil {
			t.Fatalf("tokens %v", tokens)
		}
		hasKeys(t, "token row", row, "id", "name", "created_at", "last_used_at", "expires_at")
		if len(row) != 5 {
			t.Fatalf("token row carries more: %v", row)
		}
		got := []string{}
		for k := range p {
			if k != "errors" && k != "auth" && k != "flash" && k != "escalated" && k != "ziggy" {
				got = append(got, k)
			}
		}
		sort.Strings(got)
		if fmt.Sprint(got) != "[create_url mcp_url revoke_url_template settings tokens]" {
			t.Fatalf("props sent %v", got)
		}
	})
}

func TestMCPConnectPageCreatesATokenOnce(t *testing.T) {
	f := newMCPFixture(t, true)
	rec := sendAPI(f.h["chi"], http.MethodPost, mcpTokensURL, uiAgent, "agent", `{"name":"  Claude Code on my laptop "}`)
	if rec.Code != http.StatusCreated || rec.Header().Get("Cache-Control") != "no-store, private" {
		t.Fatalf("create: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	body := mcpBody(t, rec)
	plain, _ := body["plain_text_token"].(string)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(plain) || obj(t, body, "token")["name"] != "Claude Code on my laptop" || body["mcp_url"] != "http://example.com"+mcpURL {
		t.Fatalf("answer %v", body)
	}
	token, err := f.esc.APITokens().FindByPlainText(context.Background(), plain)
	if err != nil || token == nil || token.Name != "MCP: Claude Code on my laptop" || token.Kind != models.APITokenKindMCP ||
		fmt.Sprint(token.Abilities) != "[agent]" || token.ExpiresAt != nil || token.UserID != uiAgent || token.TokenHash != services.HashAPIToken(plain) {
		t.Fatalf("token %+v %v", token, err)
	}
	if rec := mcpRPC(f.h["stdlib"], plain, "ping", nil, 1); rec.Code != http.StatusOK {
		t.Fatalf("the new token on the endpoint: %d", rec.Code)
	}
	page := visit(t, f.h["chi"], mcpPageURL, uiAgent, "agent")
	if strings.Contains(fmt.Sprint(page.Props), plain) {
		t.Fatal("the page shows the token")
	}

	for _, bad := range []string{`{"name":""}`, `{"name":"   "}`, `{"name":"` + strings.Repeat("x", 65) + `"}`, `{"name":null}`, `{}`} {
		before := f.mcpTokenCount(t)
		if rec := sendAPI(f.h["stdlib"], http.MethodPost, mcpTokensURL, uiAgent, "agent", bad); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", bad, rec.Code)
		}
		if f.mcpTokenCount(t) != before {
			t.Errorf("%s made a token", bad)
		}
	}
}

func TestMCPConnectPageRevokesOnlyTheAgentsOwnTokens(t *testing.T) {
	f := newMCPFixture(t, true)
	ctx := context.Background()
	tokens := f.esc.APITokens()
	mine, _ := tokens.ListOwned(ctx, uiAgent, models.APITokenKindMCP)
	theirs, _, _ := tokens.CreateKind(ctx, wsOther, "MCP: Theirs", []string{"agent"}, nil, models.APITokenKindMCP)
	notMCP, _, _ := tokens.Create(ctx, uiAgent, "Admin-made", []string{"agent"}, nil)
	h := f.h["chi"]
	for _, id := range []int64{theirs.ID, notMCP.ID, 999999} {
		if rec := sendAPI(h, http.MethodDelete, fmt.Sprintf("%s/%d", mcpTokensURL, id), uiAgent, "agent", ""); rec.Code != http.StatusNotFound {
			t.Errorf("token %d: %d", id, rec.Code)
		}
	}
	rec := sendAPI(f.h["stdlib"], http.MethodDelete, fmt.Sprintf("%s/%d", mcpTokensURL, mine[0].ID), uiAgent, "agent", "")
	if rec.Code != http.StatusOK || mcpBody(t, rec)["message"] != "Token revoked." {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	for id, want := range map[int64]bool{mine[0].ID: false, theirs.ID: true, notMCP.ID: true} {
		if got, _ := tokens.Get(ctx, id); (got != nil) != want {
			t.Errorf("token %d exists %v, want %v", id, got != nil, want)
		}
	}
	if rec := mcpRPC(h, f.token, "ping", nil, 1); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a revoked token: %d", rec.Code)
	}
}

func TestMCPConnectPageNeedsAgentAccess(t *testing.T) {
	f := newMCPFixture(t, true)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		if rec := send(h, http.MethodGet, mcpPageURL, customerB, "", ""); rec.Code != http.StatusForbidden {
			t.Errorf("customer: %d", rec.Code)
		}
	})
}

// --- Admin > Settings > MCP --------------------------------------------------------

const mcpSettingsURL = "/escalated/admin/settings/mcp"

func TestMCPSettingsPage(t *testing.T) {
	f := newMCPFixture(t, false)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		page := visit(t, h, mcpSettingsURL, wsAdmin, "admin")
		p := page.Props
		if page.Component != "Escalated/Admin/Settings/Mcp" ||
			fmt.Sprint(p["settings"]) != "map[mcp_allow_customer_replies:false mcp_allow_ticket_updates:true mcp_enabled:false]" ||
			p["mcp_url"] != "http://example.com"+mcpURL || p["connect_url"] != mcpPageURL || p["update_url"] != mcpSettingsURL {
			t.Fatalf("page %s %v", page.Component, p)
		}
		settings := visit(t, h, "/escalated/admin/settings", wsAdmin, "admin")
		pages := list(t, settings.Props, "setting_pages")
		row := first(t, pages, "setting_pages")
		if row["key"] != "mcp" || row["url"] != mcpSettingsURL || row["label"] != "MCP server" {
			t.Fatalf("setting_pages %v", pages)
		}
	})
}

func TestMCPSettingsSave(t *testing.T) {
	f := newMCPFixture(t, false)
	rec := send(f.h["chi"], http.MethodPost, mcpSettingsURL, wsAdmin, "admin", `{"mcp_enabled":true,"mcp_allow_customer_replies":"1","mcp_allow_ticket_updates":false}`)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	for key, want := range map[string]string{"mcp_enabled": "1", "mcp_allow_customer_replies": "1", "mcp_allow_ticket_updates": "0"} {
		if got, _ := f.esc.Store.GetSetting(ctx, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if rec := mcpRPC(f.h["chi"], f.token, "ping", nil, 1); rec.Code != http.StatusOK {
		t.Fatalf("endpoint after turning MCP on: %d", rec.Code)
	}

	g := newMCPFixture(t, false)
	rec = sendAPI(g.h["stdlib"], http.MethodPost, mcpSettingsURL, wsAdmin, "admin", `{"mcp_enabled":"maybe"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid: %d", rec.Code)
	}
	errs := obj(t, mcpBody(t, rec), "errors")
	for _, key := range []string{"mcp_enabled", "mcp_allow_customer_replies", "mcp_allow_ticket_updates"} {
		if _, ok := errs[key]; !ok {
			t.Errorf("no error for %s: %v", key, errs)
		}
	}
	if got, _ := g.esc.Store.GetSetting(ctx, "mcp_enabled"); got != "" {
		t.Fatalf("a refused save stored %q", got)
	}
}

func TestMCPSettingsAreAdminOnly(t *testing.T) {
	f := newMCPFixture(t, false)
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		if rec := send(h, http.MethodGet, mcpSettingsURL, uiAgent, "agent", ""); rec.Code != http.StatusForbidden {
			t.Errorf("GET as an agent: %d", rec.Code)
		}
		if rec := sendAPI(h, http.MethodPost, mcpSettingsURL, uiAgent, "agent", `{"mcp_enabled":true}`); rec.Code != http.StatusForbidden {
			t.Errorf("POST as an agent: %d", rec.Code)
		}
	})
}
