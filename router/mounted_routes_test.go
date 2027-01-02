package router_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/access"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/router"
)

// hostMount is one way a host mounts the package: base is what comes before
// the package's own addresses, and write how an address is written.
type hostMount struct {
	name, base string
	build      func(*escalated.Escalated) http.Handler
	write      func(string) string
}

func hostMounts() []hostMount {
	onChi := func(base string, tidy ...func(http.Handler) http.Handler) func(*escalated.Escalated) http.Handler {
		return func(esc *escalated.Escalated) http.Handler {
			r := chi.NewRouter()
			r.Use(tidy...)
			mount := func(r chi.Router) { router.MountChi(r, esc) }
			segments := strings.Split(strings.Trim(base, "/"), "/")
			for i := len(segments) - 1; i >= 0; i-- {
				if inner, segment := mount, segments[i]; segment != "" {
					mount = func(r chi.Router) { r.Route("/"+segment, inner) }
				}
			}
			mount(r)
			return r
		}
	}
	onMux := func(base string) func(*escalated.Escalated) http.Handler {
		return func(esc *escalated.Escalated) http.Handler {
			mux := http.NewServeMux()
			router.MountStdlib(mux, esc)
			if base == "" {
				return mux
			}
			outer := http.NewServeMux()
			outer.Handle(base+"/", http.StripPrefix(base, mux))
			return outer
		}
	}
	plain := func(path string) string { return path }
	slashes := func(path string) string { return strings.ReplaceAll(path, "/", "//") }
	return []hostMount{
		{"chi", "", onChi(""), plain},
		{"chi under /app", "/app", onChi("/app"), plain},
		{"chi under /app/help", "/app/help", onChi("/app/help"), plain},
		{"chi with CleanPath", "", onChi("", chimiddleware.CleanPath), slashes},
		{"chi under /app with CleanPath", "/app", onChi("/app", chimiddleware.CleanPath), slashes},
		{"chi under /app with StripSlashes", "/app", onChi("/app", chimiddleware.StripSlashes), func(path string) string { return path + "/" }},
		{"chi under /app with URLFormat", "/app", onChi("/app", chimiddleware.URLFormat), func(path string) string { return path + ".json" }},
		{"stdlib", "", onMux(""), plain},
		{"stdlib under /app", "/app", onMux("/app"), plain},
		{"stdlib under /app/help", "/app/help", onMux("/app/help"), plain},
	}
}

var routeValues = strings.NewReplacer("{id}", "1", "{user}", "1", "{record}", "1", "{linkId}", "1", "{scId}", "1",
	"{reply}", "1", "{subject}", "1", "{action}", "x", "{a}", "a", "{b}", "b", "{session}", "1", "{ticketId}", "1",
	"{macroId}", "1", "{list}", "1", "{contactId}", "1", "{template}", "1", "{newsletter}", "1", "*", "slug/page")

// staffRoutes are the registered staff routes, as method and address. With
// the admin embedded they include the addresses it moved to.
func staffRoutes(t *testing.T, esc *escalated.Escalated) [][2]string {
	t.Helper()
	r := chi.NewRouter()
	router.MountChi(r, esc)
	var out [][2]string
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		switch method {
		case http.MethodOptions, http.MethodHead, http.MethodConnect, http.MethodTrace, "QUERY":
			return nil
		}
		path, ok := strings.CutPrefix(route, "/escalated")
		if !ok || !access.Governed(path) || path == "/api/mcp" {
			// The MCP endpoint answers its own tokens only, see below.
			return nil
		}
		path = strings.TrimSuffix(routeValues.Replace(path), "/")
		if rest, admin := strings.CutPrefix(path, "/admin"); admin && esc.Embedding() {
			if _, moved := esc.StandaloneAdminPath(esc.AdminBase() + rest); moved {
				out = append(out, [2]string{method, esc.AdminBase() + rest})
				return nil
			}
		}
		out = append(out, [2]string{method, "/escalated" + path})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 250 {
		t.Fatalf("only %d staff routes found", len(out))
	}
	return out
}

func everything(cfg *escalated.Config) {
	cfg.EnableNewsletters = true
	cfg.EnableWidget = true
	cfg.Widget.Enabled = true
	cfg.APITokensEnabled = true
}

// eachHostMount runs fn for every mount, with the admin in its own place and
// embedded in the host's.
func eachHostMount(t *testing.T, fn func(t *testing.T, m hostMount, configure func(*escalated.Config))) {
	t.Helper()
	for _, m := range hostMounts() {
		t.Run(m.name, func(t *testing.T) { fn(t, m, everything) })
		t.Run(m.name+", embedded", func(t *testing.T) {
			fn(t, m, func(cfg *escalated.Config) {
				everything(cfg)
				cfg.EmbedAdmin(escalated.EmbedConfig{})
			})
		})
	}
}

func TestEveryStaffRouteNeedsItsPermissionHoweverMounted(t *testing.T) {
	eachHostMount(t, func(t *testing.T, m hostMount, configure func(*escalated.Config)) {
		f := newRolesFixture(t, rolesOn(true), configure)
		h, open := m.build(f.esc), 0
		for _, route := range staffRoutes(t, f.esc) {
			method, path := route[0], route[1]
			internal := path
			if standalone, ok := f.esc.StandaloneAdminPath(path); ok {
				internal = standalone
			}
			required, ok := access.Mapped(method, strings.TrimPrefix(internal, "/escalated"))
			if !ok {
				t.Errorf("%s %s has no permission", method, path)
			}
			if len(required) == 0 {
				// Open to every agent, or decided by the request body.
				open++
				continue
			}
			rec := send(h, method, m.write(m.base+path), staffNoRole, "admin", "")
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s without the permission: %d", method, path, rec.Code)
			}
		}
		if open > 40 {
			t.Errorf("%d routes need no permission", open)
		}
	})
}

func TestEveryStaffRouteNeedsTheSecondFactorHoweverMounted(t *testing.T) {
	eachHostMount(t, func(t *testing.T, m hostMount, configure func(*escalated.Config)) {
		f := newUIFixture(t, twoFactorOn(true), configure)
		enrol(t, f.esc, uiAgent)
		b := newBrowser(m.build(f.esc), uiAgent, "admin", "s1")
		for _, route := range staffRoutes(t, f.esc) {
			rec := b.do(route[0], m.write(m.base+route[1]), "", map[string]string{"X-Inertia": "", "Accept": "application/json"})
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "two_factor_required") {
				t.Errorf("%s %s before the challenge: %d", route[0], route[1], rec.Code)
			}
		}
	})
}

func TestSwitchedOffFeaturesAnswer404HoweverMounted(t *testing.T) {
	for _, m := range hostMounts() {
		t.Run(m.name, func(t *testing.T) {
			f := newUIFixture(t, rolesOn(false), twoFactorOn(false))
			h := m.build(f.esc)
			for _, path := range []string{"/admin/roles", "/admin/roles/create", "/admin/settings/two-factor", "/two-factor/challenge", "/admin/newsletters", "/widget/config"} {
				if rec := sendAPI(h, http.MethodGet, m.write(m.base+"/escalated"+path), uiAgent, "admin", ""); rec.Code != http.StatusNotFound {
					t.Errorf("%s while switched off: %d", path, rec.Code)
				}
			}
		})
	}
}

func TestPublicAndCustomerPagesStayOpenHoweverMounted(t *testing.T) {
	eachHostMount(t, func(t *testing.T, m hostMount, configure func(*escalated.Config)) {
		f := newRolesFixture(t, rolesOn(true), twoFactorOn(true), configure, func(cfg *escalated.Config) {
			required := true
			cfg.Access.TwoFactorRequired = &required
		})
		h := m.build(f.esc)
		for _, page := range [][2]string{
			{"/tickets", customerB}, {"/tickets/create", customerB}, {"/guest/create", ""}, {"/widget/config", ""},
		} {
			if rec := send(h, http.MethodGet, m.write(m.base+"/escalated"+page[0]), page[1], "", ""); rec.Code != http.StatusOK {
				t.Errorf("%s: %d %s", page[0], rec.Code, rec.Body.String())
			}
		}
	})
}

func TestAPITokensWorkHoweverMounted(t *testing.T) {
	for _, m := range hostMounts() {
		t.Run(m.name, func(t *testing.T) {
			f, _ := newTokenFixture(t, true)
			h := m.build(f.esc)
			_, plain, err := f.esc.APITokens().CreateKind(t.Context(), uiAgent, "t", []string{"agent"}, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			path := m.write(m.base + "/escalated/api/tickets")
			if rec := bearer(h, http.MethodGet, path, plain, ""); rec.Code != http.StatusOK {
				t.Errorf("with a token: %d %s", rec.Code, rec.Body.String())
			}
			if rec := bearer(h, http.MethodGet, path, "wrong", ""); rec.Code != http.StatusUnauthorized {
				t.Errorf("with a wrong token: %d", rec.Code)
			}
		})
	}
}

func TestMCPAnswersHoweverMounted(t *testing.T) {
	for _, m := range hostMounts() {
		t.Run(m.name, func(t *testing.T) {
			f := newMCPFixture(t, true)
			token := f.newToken(t, uiAgent, models.APITokenKindMCP, nil, "agent")
			body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
			if rec := bearer(m.build(f.esc), http.MethodPost, m.write(m.base+"/escalated/api/mcp"), token, body); rec.Code != http.StatusOK {
				t.Errorf("ping: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// The public middleware on its own, outside the routers, still finds the
// package's addresses.
func TestAccessMiddlewareOnItsOwnGuardsStaffAddresses(t *testing.T) {
	f := newRolesFixture(t, rolesOn(true))
	h := f.esc.AccessMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for path, want := range map[string]int{
		"/escalated/admin/tags":     http.StatusForbidden,
		"/app/escalated/admin/tags": http.StatusForbidden,
		"/app//escalated//admin":    http.StatusForbidden,
		"/app/escalated/tickets":    http.StatusNoContent,
		"/admin/tags":               http.StatusNoContent,
		"/escalated-news/admin":     http.StatusNoContent,
	} {
		if rec := send(h, http.MethodGet, path, staffNoRole, "admin", ""); rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
	}
}

func subPathMounts() []hostMount {
	var out []hostMount
	for _, m := range hostMounts() {
		if m.name == "chi" || m.name == "stdlib" || m.name == "chi under /app" || m.name == "chi under /app/help" || m.name == "stdlib under /app" {
			out = append(out, m)
		}
	}
	return out
}

func TestTwoFactorLinksFollowTheMount(t *testing.T) {
	for _, m := range subPathMounts() {
		for _, embed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, embedded %v", m.name, embed), func(t *testing.T) {
				on := true
				f := newUIFixture(t, twoFactorOn(true), func(cfg *escalated.Config) {
					cfg.Access.TwoFactorRequired = &on
					if embed {
						cfg.EmbedAdmin(escalated.EmbedConfig{})
					}
				})
				h := m.build(f.esc)
				asked := m.base + f.esc.AdminBase() + "/tags?page=1"

				b := newBrowser(h, uiAgent, "admin", "s1")
				wantLocation(t, b.get(asked), "not enrolled", m.base+"/escalated"+access.EnrolmentPath)

				_, codes := enrol(t, f.esc, uiAgent)
				challenge := m.base + "/escalated" + access.ChallengePath
				rec := b.get(asked)
				wantLocation(t, rec, "before the challenge", challenge)
				for _, c := range rec.Result().Cookies() {
					if want := map[bool]string{true: "/", false: m.base + "/escalated"}[embed]; c.Path != want {
						t.Errorf("cookie %s has path %q, want %q", c.Name, c.Path, want)
					}
				}
				if page := pageOf(t, b.get(challenge)); page.Props["action"] != challenge {
					t.Errorf("action %v", page.Props["action"])
				}
				wantLocation(t, b.post(challenge, `{"recovery_code":"`+codes[0]+`"}`), "after the challenge", asked)
				if rec := b.get(asked); rec.Code != http.StatusOK {
					t.Errorf("the page asked for: %d", rec.Code)
				}
			})
		}
	}
}

func TestPageLinksFollowTheMount(t *testing.T) {
	for _, m := range subPathMounts() {
		for _, embed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, embedded %v", m.name, embed), func(t *testing.T) {
				f := newUIFixture(t, func(cfg *escalated.Config) {
					cfg.RouteOverrides = map[string]escalated.NamedRoute{"login": {URI: "login"}}
					if embed {
						cfg.EmbedAdmin(escalated.EmbedConfig{})
					}
				})
				h, admin := m.build(f.esc), m.base+f.esc.AdminBase()
				page := visit(t, h, admin+"/tickets?page=1", uiAgent, "admin")

				ziggy := obj(t, page.Props, "ziggy")
				routes := obj(t, ziggy, "routes")
				for name, want := range map[string]string{
					"escalated.admin.tags.index":       admin + "/tags",
					"escalated.customer.tickets.index": m.base + "/escalated/tickets",
					"login":                            "/login",
				} {
					if got := obj(t, routes, name)["uri"]; got != strings.TrimPrefix(want, "/") {
						t.Errorf("%s is %v, want %s", name, got, want)
					}
				}
				if got := ziggy["location"]; got != "http://example.com"+admin+"/tickets?page=1" {
					t.Errorf("location %v", got)
				}
				if got := obj(t, page.Props, "tickets")["path"]; got != admin+"/tickets" {
					t.Errorf("paginator path %v", got)
				}
				if embed {
					shared := sharedEscalated(t, page)
					if got := obj(t, shared, "embed")["base_url"]; got != admin {
						t.Errorf("base_url %v", got)
					}
					for _, item := range shared["navigation"].([]any) {
						item := item.(map[string]any)
						if url, _ := item["url"].(string); !strings.HasPrefix(url, m.base+"/") || (m.base != "" && !strings.HasPrefix(url, admin) && !strings.HasPrefix(url, m.base+"/escalated/")) {
							t.Errorf("menu item %v", item)
						}
						if item["key"] == "tickets" && item["active"] != true {
							t.Error("the open page is not marked in the menu")
						}
					}
				}

				// A write goes back to the list, under the mount.
				rec := send(h, http.MethodPost, admin+"/tags", uiAgent, "admin", `{"name":"New","slug":"new","color":"#112233"}`)
				wantLocation(t, rec, "a new tag", admin+"/tags")
				rec = send(h, http.MethodPost, m.base+"/escalated/tickets", customerB, "", `{"subject":"Help","description":"Please help me","priority":"low"}`)
				if to := rec.Header().Get("Location"); !strings.HasPrefix(to, m.base+"/escalated/tickets/") {
					t.Errorf("a new ticket goes to %q (%d %s)", to, rec.Code, rec.Body.String())
				} else if rec := send(h, http.MethodGet, to, customerB, "", ""); rec.Code != http.StatusOK {
					t.Errorf("%s: %d", to, rec.Code)
				}
			})
		}
	}
}

func TestExtensionAndMCPAddressesFollowTheMount(t *testing.T) {
	for _, m := range subPathMounts() {
		t.Run(m.name, func(t *testing.T) {
			f := newMCPFixture(t, true, func(cfg *escalated.Config) { cfg.APITokensEnabled = true })
			h, prefix := m.build(f.esc), m.base+"/escalated"

			path := prefix + "/agent/browser-extensions"
			rec := send(h, http.MethodGet, path, "", "", "")
			wantLocation(t, rec, "signed out", "/login?return_to="+url.QueryEscape(path))
			if rec := send(h, http.MethodGet, path, uiAgent, "agent", ""); rec.Header().Get("X-Frame-Options") != "DENY" {
				t.Error("the page can be framed")
			}

			rec = sendAPI(h, http.MethodGet, prefix+"/api/meta", "", "", "")
			if !strings.Contains(rec.Body.String(), `"http://example.com`+prefix+`/agent/connect-extension"`) {
				t.Errorf("discovery: %s", rec.Body.String())
			}

			page := visit(t, h, prefix+"/agent/ai-assistants", uiAgent, "agent")
			if got := page.Props["mcp_url"]; got != "http://example.com"+prefix+"/api/mcp" {
				t.Errorf("mcp_url %v", got)
			}
			if got := page.Props["create_url"]; got != prefix+"/agent/ai-assistants/tokens" {
				t.Errorf("create_url %v", got)
			}
		})
	}
}

// A user's id is the same however it is written in the address, and wherever
// the admin is.
func TestUserIDsInTheAddressAreDecodedHoweverMounted(t *testing.T) {
	t.Setenv("ESCALATED_USER_KEY_TYPE", "string")
	for _, m := range subPathMounts() {
		for _, embed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, embedded %v", m.name, embed), func(t *testing.T) {
				f := newRolesFixture(t, rolesOn(true), func(cfg *escalated.Config) {
					if embed {
						cfg.EmbedAdmin(escalated.EmbedConfig{})
					}
				})
				h := m.build(f.esc)
				role := f.id(t, `SELECT id FROM escalated_roles WHERE slug = ?`, "agent")
				for written, id := range map[string]models.UserID{
					"Jos%C3%A9":              "José",
					"Ana%20Lin":              "Ana Lin",
					"north%2Feast":           "north/east",
					"Jos%C3%A9%20Lin%2Feast": "José Lin/east",
				} {
					rec := pageJSON(h, http.MethodPut, m.base+f.esc.AdminBase()+"/users/"+written+"/roles", `{"role_ids":[`+itoa(role)+`]}`)
					if rec.Code != http.StatusSeeOther {
						t.Errorf("%s: %d %s", written, rec.Code, rec.Body.String())
					}
					if slugs, err := f.esc.Roles().PermissionsOf(context.Background(), id); err != nil || len(slugs) == 0 {
						t.Errorf("%s: %q has no role (%v)", written, id, err)
					}
				}
			})
		}
	}
}

// The host's own logout, outside the path the package is mounted under,
// ends the pass. A real cookie jar: a browser goes by a cookie's path.
func TestTheHostsLogoutForgetsThePassHoweverMounted(t *testing.T) {
	for _, m := range subPathMounts() {
		for _, embed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, embedded %v", m.name, embed), func(t *testing.T) {
				f := newUIFixture(t, twoFactorOn(true), func(cfg *escalated.Config) {
					if embed {
						cfg.EmbedAdmin(escalated.EmbedConfig{})
					}
				})
				_, codes := enrol(t, f.esc, uiAgent)
				host := http.NewServeMux()
				host.Handle("/", m.build(f.esc))
				host.HandleFunc("/logout", func(w http.ResponseWriter, r *http.Request) { f.esc.TwoFactorGate().Forget(w, r) })
				server := httptest.NewServer(host)
				defer server.Close()
				jar, err := cookiejar.New(nil)
				if err != nil {
					t.Fatal(err)
				}
				client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				do := func(method, path, body string) int {
					t.Helper()
					r, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("X-Inertia", "true")
					r.Header.Set(headerUser, uiAgent)
					r.Header.Set(headerRole, "admin")
					r.Header.Set(headerSession, "s1")
					res, err := client.Do(r)
					if err != nil {
						t.Fatal(err)
					}
					_ = res.Body.Close()
					return res.StatusCode
				}

				pages := []string{m.base + f.esc.AdminBase() + "/tags", m.base + "/escalated/agent/tickets"}
				do(http.MethodPost, m.base+"/escalated"+access.ChallengePath, `{"recovery_code":"`+codes[0]+`"}`)
				for _, page := range pages {
					if code := do(http.MethodGet, page, ""); code != http.StatusOK {
						t.Errorf("%s after the challenge: %d", page, code)
					}
				}
				do(http.MethodPost, "/logout", "")
				for _, page := range pages {
					if code := do(http.MethodGet, page, ""); code != http.StatusFound {
						t.Errorf("%s after the logout: %d, want the challenge", page, code)
					}
				}
			})
		}
	}
}

func TestAccessMiddlewareOnItsOwnSendsStaffToTheChallengeUnderTheMount(t *testing.T) {
	f := newUIFixture(t, twoFactorOn(true))
	enrol(t, f.esc, uiAgent)
	guarded := f.esc.AccessMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for name, h := range map[string]http.Handler{"whole address": guarded, "StripPrefix": http.StripPrefix("/app", guarded), "StripPrefix with a slash": http.StripPrefix("/app/", guarded)} {
		rec := newBrowser(h, uiAgent, "admin", "s1").get("/app/escalated/agent/tickets?page=2")
		wantLocation(t, rec, name, "/app/escalated"+access.ChallengePath)
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Value != "/app/escalated/agent/tickets?page=2" || cookies[0].Path != "/app/escalated" {
			t.Errorf("%s: remembered %v", name, cookies)
		}
	}
}

func TestMenuLinksOfTheHostsOwnStayHoweverMounted(t *testing.T) {
	for _, m := range subPathMounts() {
		t.Run(m.name, func(t *testing.T) {
			f := newUIFixture(t, func(cfg *escalated.Config) {
				cfg.RouteOverrides = map[string]escalated.NamedRoute{"escalated.admin.reports": {URI: "company/reports"}}
				cfg.EmbedAdmin(escalated.EmbedConfig{})
			})
			admin := m.base + f.esc.AdminBase()
			page := visit(t, m.build(f.esc), admin+"/tags", uiAgent, "admin")
			for _, item := range sharedEscalated(t, page)["navigation"].([]any) {
				item := item.(map[string]any)
				if item["key"] == "reports" && item["url"] != "/company/reports" {
					t.Errorf("reports: %v", item["url"])
				}
				if item["key"] == "tags" && (item["url"] != admin+"/tags" || item["active"] != true) {
					t.Errorf("tags: %v", item)
				}
			}
		})
	}
}

func TestMCPSettingsLinksFollowTheAdmin(t *testing.T) {
	for _, m := range subPathMounts() {
		for _, embed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, embedded %v", m.name, embed), func(t *testing.T) {
				f := newMCPFixture(t, true, func(cfg *escalated.Config) {
					if embed {
						cfg.EmbedAdmin(escalated.EmbedConfig{})
					}
				})
				h, want := m.build(f.esc), m.base+f.esc.AdminBase()+"/settings/mcp"
				page := visit(t, h, m.base+f.esc.AdminBase()+"/settings", uiAgent, "admin")
				if got := first(t, list(t, page.Props, "setting_pages"), "setting_pages")["url"]; got != want {
					t.Errorf("the link is %v, want %s", got, want)
				}
				if got := visit(t, h, want, uiAgent, "admin").Props["update_url"]; got != want {
					t.Errorf("update_url is %v, want %s", got, want)
				}
			})
		}
	}
}
