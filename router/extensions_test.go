package router_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	escalated "github.com/escalated-dev/escalated-go"
)

const extensionPage = "/escalated/agent/connect-extension"
const extensionAPI = "/escalated/api"
const extensionURI = "https://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.chromiumapp.org/"
const extensionVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"

func TestExtensionConnect(t *testing.T) {
	f := newMCPFixture(t, false, func(c *escalated.Config) { c.APITokensEnabled = true })
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		meta := sendAPI(h, "GET", extensionAPI+"/meta", "", "", "")
		if hname := t.Name(); strings.HasSuffix(hname, "/chi") && !strings.Contains(meta.Header().Get("Vary"), "X-Inertia") {
			t.Error("discovery lost Inertia cache variation")
		}
		if meta.Code != 200 || !strings.Contains(meta.Body.String(), extensionPage) || !strings.Contains(meta.Header().Get("Vary"), "Authorization") || strings.Contains(meta.Body.String(), "backend_version") {
			t.Fatalf("discovery %d", meta.Code)
		}
		details := url.Values{"state": {"my-state"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"}, "redirect_uri": {extensionURI}, "client_name": {"Inbox"}}
		page := send(h, "GET", extensionPage+"?"+details.Encode(), uiAgent, "agent", "")
		if page.Code != 200 || !strings.Contains(page.Body.String(), "Escalated/Agent/ConnectExtension") || page.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("page %d", page.Code)
		}
		var csrf *http.Cookie
		for _, c := range page.Result().Cookies() {
			if c.Name == "XSRF-TOKEN" {
				csrf = c
			}
		}
		if csrf == nil {
			t.Fatal("missing CSRF cookie")
		}
		request := func(method, path, body, bearer string, session bool) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if session {
				req.Header.Set(headerUser, uiAgent)
				req.Header.Set(headerRole, "agent")
				req.AddCookie(csrf)
				req.Header.Set("X-XSRF-TOKEN", csrf.Value)
			}
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}
		body, _ := json.Marshal(map[string]string{"state": "my-state", "code_challenge": details.Get("code_challenge"), "code_challenge_method": "S256", "redirect_uri": extensionURI, "client_name": "Inbox"})
		if res := sendAPI(h, "POST", extensionPage+"/approve", uiAgent, "agent", string(body)); res.Code != 403 {
			t.Fatalf("no CSRF %d", res.Code)
		}
		approve := func() string {
			res := request("POST", extensionPage+"/approve", string(body), "", true)
			location, err := url.Parse(res.Header().Get("Location"))
			if err != nil || res.Code != 302 || !strings.HasPrefix(location.String(), extensionURI+"?") || location.Query().Get("state") != "my-state" || location.Query().Get("code") == "" {
				t.Fatalf("approval %d", res.Code)
			}
			return location.Query().Get("code")
		}
		exchange := func(code, verifier string) *httptest.ResponseRecorder {
			payload, _ := json.Marshal(map[string]string{"code": code, "redirect_uri": extensionURI, "code_verifier": verifier})
			return request("POST", extensionAPI+"/auth/exchange", string(payload), "", false)
		}
		redeem := func(code string) string {
			res := exchange(code, extensionVerifier)
			var token struct{ Token string }
			if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &token) != nil || token.Token == "" || res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("exchange %d", res.Code)
			}
			if r := request("GET", extensionAPI+"/meta", "", token.Token, false); !strings.Contains(r.Body.String(), "backend_version") {
				t.Fatal("no private version")
			}
			return token.Token
		}
		revoke := func(token string) int { return request("POST", extensionAPI+"/auth/revoke", "", token, false).Code }
		code := approve()
		token := redeem(code)
		if res := send(h, "GET", "/escalated/agent/browser-extensions", uiAgent, "agent", ""); res.Code != 200 || !strings.Contains(res.Body.String(), "Browser extension (Inbox)") || strings.Contains(res.Body.String(), token) {
			t.Fatalf("tokens %d", res.Code)
		}
		if exchange(code, extensionVerifier).Code != 400 || revoke(token) != 401 {
			t.Fatal("replay did not revoke")
		}
		other := redeem(approve())
		if revoke(other) != 204 || revoke(other) != 401 {
			t.Fatal("revoke")
		}
		code = approve()
		if exchange(code, strings.Repeat("a", 43)).Code != 400 || exchange(code, extensionVerifier).Code != 400 {
			t.Fatal("failed verifier must consume code")
		}
		for range 5 {
			if exchange("unknown", extensionVerifier).Code != 400 {
				t.Fatal("rate limited early")
			}
		}
		if res := exchange("unknown", extensionVerifier); res.Code != 429 || res.Header().Get("Retry-After") == "" {
			t.Fatal("missing rate limit")
		}
	})
}

func TestExtensionRedirect(t *testing.T) {
	f := newMCPFixture(t, false, func(c *escalated.Config) { c.APITokensEnabled = true })
	f.eachMount(t, func(t *testing.T, h http.Handler) {
		for _, value := range []string{extensionURI + "\n", extensionURI + "?bad", extensionURI + "path", "https://example.org/"} {
			rec := sendAPI(h, "GET", extensionPage+"?redirect_uri="+url.QueryEscape(value), "", "", "")
			if rec.Code != 400 || rec.Header().Get("Location") != "" || rec.Header().Get("X-Frame-Options") != "DENY" {
				t.Fatalf("redirect %d", rec.Code)
			}
		}
	})
}
