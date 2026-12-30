package router_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/migrations"
	"github.com/escalated-dev/escalated-go/router"
)

// With a table prefix of its own, everything the admin makes is stored in and
// read from those tables. The ones with the default prefix belong to another
// install in the same database.
func TestAdminRecordsUseTheConfiguredTablePrefix(t *testing.T) {
	for name, mount := range map[string]func(*escalated.Escalated) http.Handler{
		"chi":    func(e *escalated.Escalated) http.Handler { r := chi.NewRouter(); router.MountChi(r, e); return r },
		"stdlib": func(e *escalated.Escalated) http.Handler { m := http.NewServeMux(); router.MountStdlib(m, e); return m },
	} {
		for _, prefix := range []string{"desk_", "esc", "escalated_desk_"} {
			t.Run(name+" "+prefix, func(t *testing.T) { checkTablePrefix(t, prefix, mount) })
		}
	}
}

func checkTablePrefix(t *testing.T, prefix string, mount func(*escalated.Escalated) http.Handler) {
	db := testdb.Open(t)
	cfg := escalated.DefaultConfig()
	cfg.DB, cfg.TablePrefix, cfg.UIEnabled = db, prefix, true
	cfg.AdminCheck = func(*http.Request) bool { return true }
	cfg.AgentCheck = cfg.AdminCheck
	migrate, open := migrations.Migrate, escalated.New
	if testdb.Dialect(t) == "sqlite" {
		migrate, open = migrations.MigrateSQLite, escalated.NewSQLite
	}
	if err := migrate(db, cfg.TablePrefix); err != nil {
		t.Fatal(err)
	}
	esc, err := open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := mount(esc)
	do := func(method, path, body string) string {
		t.Helper()
		r := httptest.NewRequest(method, "/escalated/admin"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code >= 300 {
			t.Errorf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}

	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer hook.Close()
	do("POST", "/canned-responses", `{"title":"Ours","body":"Hello"}`)
	do("POST", "/macros", `{"name":"Ours","is_shared":true,"actions":[{"type":"add_note","value":"x"}]}`)
	do("POST", "/automations", `{"name":"Ours","conditions":[{"field":"hours_since_created","operator":">","value":1}],"actions":[{"type":"add_note","value":"x"}]}`)
	do("POST", "/kb-categories", `{"name":"Ours"}`)
	do("POST", "/kb/articles", `{"title":"Ours","body":"Hello"}`)
	if _, err := db.Exec(`INSERT INTO ` + prefix + `webhooks (url, events, active) VALUES ('` + hook.URL + `', '["ticket.created"]', TRUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ` + prefix + `agent_capacity (user_id, channel, max_concurrent, current_count) VALUES (77, 'Ours', 5, 0)`); err != nil {
		t.Fatal(err)
	}
	webhooks := esc.NewTicketService().Webhooks
	webhooks.Client = hook.Client()
	webhooks.Dispatch("ticket.created", map[string]any{})

	for _, path := range []string{"/canned-responses", "/macros", "/automations", "/kb-categories", "/kb/articles", "/capacity"} {
		if body := do("GET", path, ""); !strings.Contains(body, "Ours") {
			t.Errorf("%s does not list what is in the table: %s", path, body)
		}
	}
	for _, table := range []string{"canned_responses", "macros", "automations", "article_categories", "articles", "webhook_deliveries"} {
		var ours, others int
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM `+prefix+table+`), (SELECT COUNT(*) FROM escalated_`+table+`)`).Scan(&ours, &others); err != nil {
			t.Fatal(err)
		}
		if ours != 1 || others != 0 {
			t.Errorf("%s: %d rows with the configured prefix, %d with the default one, want 1 and 0", table, ours, others)
		}
	}
}
