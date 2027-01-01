package handlers

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/internal/testdb"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/renderer"
	"github.com/escalated-dev/escalated-go/services/newsletter"
	_ "modernc.org/sqlite"
)

func newsletterHandlerTest(t *testing.T, permission func(*http.Request, string) bool) (*NewsletterHandler, *sql.DB, *newsletter.SQLStore) {
	t.Helper()
	db := testdb.Open(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "default.html"), []byte(`<!doctype html><body>{{.Body}}</body>`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newsletter.NewSQLStore(db, testdb.Prefix, testdb.Dialect(t))
	bounces := newsletter.NewBounceSuppressionStore(store)
	segments := newsletter.NewContactSegmentResolver(store)
	planner := newsletter.NewNewsletterPlanner(store, segments, bounces)
	newsRender := newsletter.NewRenderer(newsletter.Config{BaseURL: "https://app.test", ThemesDir: dir, DefaultTheme: "default", TrackingEnabled: false})
	tracker := newsletter.NewNewsletterTracker(store, bounces)
	h := NewNewsletterHandler(store, renderer.NewJSONRenderer(), newsRender, planner, tracker, nil,
		// A number: PostgreSQL stores it in created_by, a BIGINT by default.
		func(*http.Request) models.UserID { return "1" }, permission,
		NewsletterHandlerConfig{Enabled: true, DefaultTheme: "default", ThemesDir: dir, TrackingEnabled: true, BatchSize: 50, RateLimitPerMinute: 60})
	return h, db, store
}

func TestNewsletterHandler_PermissionDenied(t *testing.T) {
	h, db, _ := newsletterHandlerTest(t, func(*http.Request, string) bool { return false })
	defer db.Close()
	rec := httptest.NewRecorder()
	h.CampaignIndex(rec, httptest.NewRequest(http.MethodGet, "/admin/newsletters", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403 got %d", rec.Code)
	}
}

func TestNewsletterHandler_ViewUnknownAlways200(t *testing.T) {
	h, db, _ := newsletterHandlerTest(t, nil)
	defer db.Close()
	req := httptest.NewRequest(http.MethodGet, "/escalated/n/v/missing", nil)
	req.SetPathValue("token", "missing")
	rec := httptest.NewRecorder()
	h.ViewInBrowser(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Email unavailable") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestNewsletterHandler_ClickRejectsUnsafeURL(t *testing.T) {
	h, db, _ := newsletterHandlerTest(t, nil)
	defer db.Close()
	req := httptest.NewRequest(http.MethodGet, "/escalated/n/c/tok?u=amF2YXNjcmlwdDphbGVydCgxKQ", nil)
	req.SetPathValue("token", "tok")
	rec := httptest.NewRecorder()
	h.Click(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400 got %d", rec.Code)
	}
}

func TestNewsletterHandler_SendgridWebhookRecordsHardBounce(t *testing.T) {
	h, db, store := newsletterHandlerTest(t, nil)
	defer db.Close()
	ctx := context.Background()
	list := &models.NewsletterList{Name: "List", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	res, err := sqldialect.ExecInsert(db, `INSERT INTO escalated_contacts (email, metadata, created_at, updated_at) VALUES ('a@example.test', '{}', ?, ?)`, time.Now(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	contactID, _ := res.LastInsertId()
	nid := int64(0)
	if err := db.QueryRow(sqldialect.Rebind(db, `INSERT INTO escalated_newsletters (subject, from_email, target_list_id, status, created_at, updated_at) VALUES ('S', 'from@example.test', ?, 'sending', ?, ?) RETURNING id`), list.ID, time.Now(), time.Now()).Scan(&nid); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertDelivery(ctx, &models.NewsletterDelivery{NewsletterID: nid, ContactID: contactID, EmailAtSend: "a@example.test", Status: models.DeliverySent, TrackingToken: "abc123"}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/escalated/webhooks/newsletter/sendgrid", strings.NewReader(`[{"event":"dropped","smtp-id":"<n-1-abc123@app.test>","reason":"bad"}]`))
	rec := httptest.NewRecorder()
	h.WebhookSendgrid(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200 got %d", rec.Code)
	}
	d, _ := store.GetDeliveryByToken(ctx, "abc123")
	if d.Status != models.DeliveryBounced {
		t.Fatalf("want bounced got %s", d.Status)
	}
}

func TestNewsletterHandler_UpdateOnlyBeforeSendingStarts(t *testing.T) {
	canSend := false
	h, db, store := newsletterHandlerTest(t, func(_ *http.Request, perm string) bool { return canSend || perm != "newsletters.send" })
	defer db.Close()
	ctx := context.Background()
	list := &models.NewsletterList{Name: "List", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	n := &models.Newsletter{Subject: "Original", FromEmail: "from@example.test", TargetListID: list.ID, Status: models.NewsletterDraft}
	if err := store.CreateNewsletter(ctx, n); err != nil {
		t.Fatal(err)
	}
	update := func(subject, status string) int {
		body := fmt.Sprintf(`{"subject":%q,"from_email":"from@example.test","target_list_id":%d,"status":%q}`, subject, list.ID, status)
		req := httptest.NewRequest(http.MethodPut, "/admin/newsletters/1", strings.NewReader(body))
		req.SetPathValue("newsletter", fmt.Sprint(n.ID))
		rec := httptest.NewRecorder()
		h.CampaignUpdate(rec, req)
		return rec.Code
	}
	subject := func() string {
		got, err := store.GetNewsletter(ctx, n.ID)
		if err != nil || got == nil {
			t.Fatalf("newsletter: %v", err)
		}
		return got.Subject
	}

	if code := update("Draft edit", ""); code != http.StatusSeeOther || subject() != "Draft edit" {
		t.Fatalf("draft: %d %q", code, subject())
	}
	for _, status := range []models.NewsletterStatus{models.NewsletterSending, models.NewsletterPaused, models.NewsletterSent, models.NewsletterFailed} {
		canSend = true
		if err := store.SetNewsletterStatus(ctx, n.ID, status, nil); err != nil {
			t.Fatal(err)
		}
		if code := update("Changed", "sending"); code != http.StatusUnprocessableEntity || subject() != "Draft edit" {
			t.Errorf("%s: %d %q, want 422 and no change", status, code, subject())
		}
	}

	// A scheduled newsletter needs the send permission, also to turn it back
	// into a draft.
	canSend = false
	if err := store.SetNewsletterStatus(ctx, n.ID, models.NewsletterScheduled, nil); err != nil {
		t.Fatal(err)
	}
	if code := update("Changed", ""); code != http.StatusForbidden || subject() != "Draft edit" {
		t.Errorf("scheduled without send: %d %q", code, subject())
	}
	canSend = true
	if code := update("Scheduled edit", "scheduled"); code != http.StatusSeeOther || subject() != "Scheduled edit" {
		t.Errorf("scheduled with send: %d %q", code, subject())
	}

	// The status is checked again as the change is saved.
	if ok, err := store.UpdateNewsletterFrom(ctx, n, models.NewsletterDraft); ok || err != nil {
		t.Errorf("updated from a status it no longer has: %v %v", ok, err)
	}

	// A database error is not a missing newsletter.
	n.ID += 1000
	if code := update("Changed", ""); code != http.StatusNotFound {
		t.Errorf("unknown newsletter: %d", code)
	}
	_ = db.Close()
	if code := update("Changed", ""); code != http.StatusInternalServerError {
		t.Errorf("database error: %d", code)
	}
}

// Mailed links are signed for their delivery. Mail sent before that still
// works for the links its newsletter contains, and nothing else redirects.
func TestNewsletterHandler_ClickFollowsOnlyMailedLinks(t *testing.T) {
	h, db, store := newsletterHandlerTest(t, nil)
	defer db.Close()
	ctx := context.Background()
	render := newsletter.NewRenderer(newsletter.Config{
		BaseURL: "https://app.test", ThemesDir: h.cfg.ThemesDir, DefaultTheme: "default", TrackingEnabled: true,
		MarkdownToHTML: func(md string) string { return md }, LinkKey: store.LinkKey,
	})
	h.newsRender = render

	list := &models.NewsletterList{Name: "List", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	contact := &models.Contact{Email: "a@example.test"}
	if err := store.CreateContact(ctx, contact); err != nil {
		t.Fatal(err)
	}
	const target = "https://shop.example/offer"
	body := `<a href="` + target + `">Offer</a>`
	n := &models.Newsletter{Subject: "S", FromEmail: "from@example.test", TargetListID: list.ID, BodyMarkdown: &body, Status: models.NewsletterSent}
	if err := store.CreateNewsletter(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertDelivery(ctx, &models.NewsletterDelivery{NewsletterID: n.ID, ContactID: contact.ID, EmailAtSend: contact.Email, Status: models.DeliverySent, TrackingToken: "tok"}); err != nil {
		t.Fatal(err)
	}
	d, err := store.GetDeliveryByToken(ctx, "tok")
	if err != nil || d == nil {
		t.Fatalf("delivery: %v", err)
	}
	click := func(token, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/escalated/n/c/"+token+"?"+query, nil)
		req.SetPathValue("token", token)
		rec := httptest.NewRecorder()
		h.Click(rec, req)
		return rec
	}
	unsigned := func(to string) string { return "u=" + base64.RawURLEncoding.EncodeToString([]byte(to)) }
	follows := func(what, token, query string) {
		t.Helper()
		if rec := click(token, query); rec.Code != http.StatusFound || rec.Header().Get("Location") != target {
			t.Errorf("%s: %d to %q", what, rec.Code, rec.Header().Get("Location"))
		}
	}
	refuses := func(what, token, query string) {
		t.Helper()
		if rec := click(token, query); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d to %q", what, rec.Code, rec.Header().Get("Location"))
		}
	}

	mail, err := render.Render(d, n, contact, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, link, ok := strings.Cut(mail, "/escalated/n/c/tok?")
	if !ok {
		t.Fatalf("no tracked link in %s", mail)
	}
	link = strings.ReplaceAll(link[:strings.Index(link, `"`)], "&amp;", "&")
	if !strings.Contains(link, "&s=") {
		t.Fatalf("the link is not signed: %s", link)
	}
	signature := link[strings.Index(link, "&s="):]

	follows("signed link", "tok", link)
	follows("link mailed before links were signed", "tok", unsigned(target))
	refuses("another address", "tok", unsigned("https://elsewhere.example/"))
	refuses("another address with that signature", "tok", unsigned("https://elsewhere.example/")+signature)
	refuses("unknown token", "other", unsigned(target))
	refuses("signature of another delivery", "other", link)

	// A link with the contact's address is the one mailed, whatever it is now.
	personal := `<a href="` + target + `?for={{contact.email}}">Offer</a>`
	for _, change := range []struct {
		q   string
		arg string
	}{
		{`UPDATE escalated_newsletters SET body_markdown = ?`, personal},
		{`UPDATE escalated_contacts SET email = ?`, "new@example.test"},
	} {
		if _, err := db.Exec(sqldialect.Rebind(db, change.q), change.arg); err != nil {
			t.Fatal(err)
		}
	}
	if rec := click("tok", unsigned(target+"?for=a@example.test")); rec.Code != http.StatusFound {
		t.Errorf("link with the address mailed to: %d", rec.Code)
	}
	refuses("link with another address", "tok", unsigned(target+"?for=new@example.test"))
	if _, err := db.Exec(sqldialect.Rebind(db, `UPDATE escalated_newsletters SET body_markdown = ?`), body); err != nil {
		t.Fatal(err)
	}

	// Nothing was mailed yet, or ever; old rows that were have no sent_at.
	for _, status := range []models.NewsletterDeliveryStatus{models.DeliveryPending, models.DeliveryQueued, models.DeliverySuppressed, models.DeliveryFailed, models.DeliveryBounced, models.DeliveryComplained, models.DeliverySent} {
		if _, err := db.Exec(sqldialect.Rebind(db, `UPDATE escalated_newsletter_deliveries SET status = ?, sent_at = NULL`), string(status)); err != nil {
			t.Fatal(err)
		}
		switch status {
		case models.DeliverySent, models.DeliveryBounced, models.DeliveryComplained:
			follows("unsigned link, "+string(status), "tok", unsigned(target))
		default:
			refuses("unsigned link, "+string(status), "tok", unsigned(target))
		}
	}

	// The signature holds when the newsletter no longer shows the link.
	if _, err := db.Exec(`UPDATE escalated_newsletters SET body_markdown = 'Gone'`); err != nil {
		t.Fatal(err)
	}
	follows("signed link of a newsletter without it", "tok", link)
	refuses("unsigned link of a newsletter without it", "tok", unsigned(target))

	// What the mail took from a template counts only while that is unchanged.
	tpl := &models.NewsletterTemplate{Name: "T", Theme: "default", BodyMarkdown: body}
	if err := store.CreateTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	sent := time.Now().UTC()
	set := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(sqldialect.Rebind(db, q), args...); err != nil {
			t.Fatal(err)
		}
	}
	set(`UPDATE escalated_newsletter_deliveries SET sent_at = ?`, sent)
	set(`UPDATE escalated_newsletters SET template_id = ?`, tpl.ID)
	for _, c := range []struct {
		what        string
		body, theme any
		uses        bool
	}{
		{"body of the template", nil, "default", true},
		{"empty body of its own", "", "default", true},
		{"theme of the template", body, nil, true},
		{"empty theme of its own", body, "", true},
		{"nothing of the template", body, "default", false},
	} {
		set(`UPDATE escalated_newsletters SET body_markdown = ?, theme = ?`, c.body, c.theme)
		set(`UPDATE escalated_newsletter_templates SET updated_at = ?`, sent.Add(-time.Hour))
		follows(c.what, "tok", unsigned(target))
		set(`UPDATE escalated_newsletter_templates SET updated_at = ?`, sent.Add(time.Hour))
		if c.uses {
			refuses(c.what+", changed since", "tok", unsigned(target))
		} else {
			follows(c.what+", changed since", "tok", unsigned(target))
		}
	}

	// Previews, test mails and the browser page link directly.
	preview, err := render.Render(&models.NewsletterDelivery{TrackingToken: "preview"}, n, contact, nil)
	if err != nil || strings.Contains(preview, "/n/c/") || !strings.Contains(preview, `href="`+target+`"`) {
		t.Errorf("preview: %v %s", err, preview)
	}
	page, err := render.RenderForBrowser(d, n, contact, nil)
	if err != nil || strings.Contains(page, "/n/c/") {
		t.Errorf("browser page: %v %s", err, page)
	}
	// One key for the install, whichever store reads it.
	other := newsletter.NewSQLStore(db, testdb.Prefix, testdb.Dialect(t))
	if len(store.LinkKey()) != 64 || string(other.LinkKey()) != string(store.LinkKey()) {
		t.Error("the link key changes")
	}
}

type noopMailer struct{}

func (noopMailer) SendNewsletter(context.Context, newsletter.MailMessage) error { return nil }

// "Send now" that fails leaves the newsletter as it was, to be sent again.
func TestNewsletterHandler_SendNowStartsAllOrNothing(t *testing.T) {
	h, db, store := newsletterHandlerTest(t, nil)
	defer db.Close()
	h.mailer = noopMailer{}
	ctx := context.Background()
	list := &models.NewsletterList{Name: "List", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	contact := &models.Contact{Email: "a@example.test"}
	if err := store.CreateContact(ctx, contact); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMember(ctx, list.ID, contact.ID, nil); err != nil {
		t.Fatal(err)
	}
	send := func(handle http.HandlerFunc, id, subject string) int {
		body := fmt.Sprintf(`{"subject":%q,"from_email":"from@example.test","target_list_id":%d,"status":"sending"}`, subject, list.ID)
		req := httptest.NewRequest(http.MethodPost, "/admin/newsletters", strings.NewReader(body))
		req.SetPathValue("newsletter", id)
		rec := httptest.NewRecorder()
		handle(rec, req)
		return rec.Code
	}
	state := func() (id int64, status string, deliveries int) {
		t.Helper()
		if err := db.QueryRow(`SELECT id, status, (SELECT COUNT(*) FROM escalated_newsletter_deliveries) FROM escalated_newsletters`).Scan(&id, &status, &deliveries); err != nil {
			t.Fatal(err)
		}
		return
	}
	rename := func(from, to string) {
		t.Helper()
		if _, err := db.Exec(`ALTER TABLE escalated_newsletter_deliveries RENAME COLUMN ` + from + ` TO ` + to); err != nil {
			t.Fatal(err)
		}
	}

	// Someone edits the new one before it starts: nothing goes out.
	if testdb.Dialect(t) == "sqlite" {
		if _, err := db.Exec(`CREATE TRIGGER edited AFTER INSERT ON escalated_newsletters BEGIN UPDATE escalated_newsletters SET body_markdown = 'Other'; END`); err != nil {
			t.Fatal(err)
		}
		code := send(h.CampaignStore, "", "S")
		if _, status, deliveries := state(); code != http.StatusConflict || status != "draft" || deliveries != 0 {
			t.Errorf("edited before it started: %d, %s with %d deliveries", code, status, deliveries)
		}
		if _, err := db.Exec(`DROP TRIGGER edited`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM escalated_newsletters`); err != nil {
			t.Fatal(err)
		}
	}

	rename("tracking_token", "gone")
	if code := send(h.CampaignStore, "", "S"); code != http.StatusInternalServerError {
		t.Errorf("new: %d", code)
	}
	id, status, _ := state()
	if status != "draft" {
		t.Errorf("new one that failed is %s", status)
	}
	at := time.Now().Add(time.Hour)
	if _, err := db.Exec(sqldialect.Rebind(db, `UPDATE escalated_newsletters SET status = 'scheduled', scheduled_at = ?`), at); err != nil {
		t.Fatal(err)
	}
	if code := send(h.CampaignUpdate, fmt.Sprint(id), "Edited"); code != http.StatusInternalServerError {
		t.Errorf("scheduled: %d", code)
	}
	if n, err := store.GetNewsletter(ctx, id); err != nil || n.Status != models.NewsletterScheduled || n.ScheduledAt == nil || n.Subject != "S" {
		t.Errorf("scheduled one that failed: %+v %v", n, err)
	}

	rename("gone", "tracking_token")
	if code := send(h.CampaignUpdate, fmt.Sprint(id), "Edited"); code != http.StatusSeeOther {
		t.Errorf("again: %d", code)
	}
	if _, status, deliveries := state(); status != "sending" || deliveries != 1 {
		t.Errorf("sent now: %s with %d deliveries", status, deliveries)
	}
	if n, err := store.GetNewsletter(ctx, id); err != nil || n.Subject != "Edited" {
		t.Errorf("the edit was not saved: %+v %v", n, err)
	}
	if code := send(h.CampaignStore, "", "New"); code != http.StatusSeeOther {
		t.Errorf("new one sent now: %d", code)
	}
}

// A draft that starts sending while it is being deleted stays.
func TestNewsletterHandler_DeletesOnlyADraft(t *testing.T) {
	h, db, store := newsletterHandlerTest(t, nil)
	defer db.Close()
	ctx := context.Background()
	list := &models.NewsletterList{Name: "List", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	n := &models.Newsletter{Subject: "S", FromEmail: "from@example.test", TargetListID: list.ID, Status: models.NewsletterSending}
	if err := store.CreateNewsletter(ctx, n); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.DeleteNewsletterFrom(ctx, n.ID, models.NewsletterDraft); ok || err != nil {
		t.Errorf("deleted while sending: %v %v", ok, err)
	}
	destroy := func() int {
		req := httptest.NewRequest(http.MethodDelete, "/admin/newsletters/1", nil)
		req.SetPathValue("newsletter", fmt.Sprint(n.ID))
		rec := httptest.NewRecorder()
		h.CampaignDestroy(rec, req)
		return rec.Code
	}
	if code := destroy(); code != http.StatusUnprocessableEntity {
		t.Errorf("sending: %d", code)
	}
	if err := store.SetNewsletterStatus(ctx, n.ID, models.NewsletterDraft, nil); err != nil {
		t.Fatal(err)
	}
	if testdb.Dialect(t) == "sqlite" {
		// The statement finds no draft any more.
		if _, err := db.Exec(`CREATE TRIGGER started BEFORE DELETE ON escalated_newsletters BEGIN SELECT RAISE(IGNORE); END`); err != nil {
			t.Fatal(err)
		}
		if code := destroy(); code != http.StatusConflict {
			t.Errorf("started meanwhile: %d", code)
		}
		if _, err := db.Exec(`DROP TRIGGER started`); err != nil {
			t.Fatal(err)
		}
	}
	if code := destroy(); code != http.StatusSeeOther {
		t.Errorf("draft: %d", code)
	}
	if got, err := store.GetNewsletter(ctx, n.ID); err != nil || got != nil {
		t.Errorf("still there: %v %v", got, err)
	}
}
