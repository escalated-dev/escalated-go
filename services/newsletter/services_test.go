package newsletter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/internal/testdb"

	"github.com/escalated-dev/escalated-go/models"
	_ "modernc.org/sqlite"
)

type fakeMailer struct {
	sent int
	err  error
}

func (m *fakeMailer) SendNewsletter(context.Context, MailMessage) error {
	m.sent++
	return m.err
}

func newsletterTestDB(t *testing.T) (*sql.DB, *SQLStore, string) {
	t.Helper()
	db := testdb.Open(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "default.html"), []byte(`<!doctype html><body>{{.Body}}</body>`), 0o600); err != nil {
		t.Fatal(err)
	}
	return db, NewSQLStore(db, testdb.Prefix, testdb.Dialect(t)), dir
}

func seedContact(t *testing.T, db *sql.DB, email string, optedOut bool) int64 {
	t.Helper()
	var opt any
	if optedOut {
		opt = time.Now()
	}
	res, err := sqldialect.ExecInsert(db, `INSERT INTO escalated_contacts (email, metadata, marketing_opt_out_at, created_at, updated_at) VALUES (?, '{}', ?, ?, ?)`, email, opt, time.Now(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func seedNewsletter(t *testing.T, db *sql.DB, listID int64, status string) int64 {
	t.Helper()
	res, err := sqldialect.ExecInsert(db, `INSERT INTO escalated_newsletters (subject, from_email, target_list_id, status, created_at, updated_at) VALUES ('Hello', 'from@example.test', ?, ?, ?, ?)`, listID, status, time.Now(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestPlannerSkipsOptOutAndSuppressed(t *testing.T) {
	db, store, _ := newsletterTestDB(t)
	defer db.Close()
	ctx := context.Background()
	list := &models.NewsletterList{Name: "Static", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	c1 := seedContact(t, db, "a@example.test", false)
	c2 := seedContact(t, db, "b@example.test", true)
	c3 := seedContact(t, db, "c@example.test", false)
	_ = store.AddMember(ctx, list.ID, c1, nil)
	_ = store.AddMember(ctx, list.ID, c2, nil)
	_ = store.AddMember(ctx, list.ID, c3, nil)
	nid := seedNewsletter(t, db, list.ID, "draft")
	n, _ := store.GetNewsletter(ctx, nid)
	bounces := NewBounceSuppressionStore(store)
	if err := bounces.MarkBounced(ctx, "c@example.test"); err != nil {
		t.Fatal(err)
	}
	planner := NewNewsletterPlanner(store, NewContactSegmentResolver(store), bounces)
	if err := planner.Plan(ctx, n); err != nil {
		t.Fatal(err)
	}
	var total, rows int
	if err := db.QueryRow(sqldialect.Rebind(db, `SELECT summary_total FROM escalated_newsletters WHERE id=?`), nid).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(sqldialect.Rebind(db, `SELECT COUNT(*) FROM escalated_newsletter_deliveries WHERE newsletter_id=?`), nid).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if total != 1 || rows != 1 {
		t.Fatalf("want one planned delivery, summary=%d rows=%d", total, rows)
	}
}

func TestDispatcherRateLimitBackoffAndFinalize(t *testing.T) {
	db, store, themes := newsletterTestDB(t)
	defer db.Close()
	ctx := context.Background()
	list := &models.NewsletterList{Name: "Static", Kind: models.NewsletterListStatic}
	_ = store.CreateList(ctx, list)
	c1 := seedContact(t, db, "a@example.test", false)
	c2 := seedContact(t, db, "b@example.test", false)
	nid := seedNewsletter(t, db, list.ID, "sending")
	for _, cid := range []int64{c1, c2} {
		token, _ := randomToken()
		_ = store.InsertDelivery(ctx, &models.NewsletterDelivery{NewsletterID: nid, ContactID: cid, EmailAtSend: "x@example.test", Status: models.DeliveryPending, TrackingToken: token})
	}
	mailer := &fakeMailer{}
	dispatcher := NewNewsletterDispatcher(store, NewRenderer(Config{BaseURL: "https://app.test", ThemesDir: themes, DefaultTheme: "default", TrackingEnabled: false}), mailer, DispatcherConfig{
		EnableNewsletters: true, BatchSize: 10, RateLimitPerMinute: 1, AutoPauseThreshold: 100,
	})
	if err := dispatcher.DispatchBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if mailer.sent != 1 {
		t.Fatalf("first tick should send one due to rate limit, got %d", mailer.sent)
	}
	if err := dispatcher.DispatchBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if mailer.sent != 1 {
		t.Fatalf("second same-minute tick should be rate limited, got %d", mailer.sent)
	}

	failing := &fakeMailer{err: errors.New("smtp down")}
	dispatcher = NewNewsletterDispatcher(store, NewRenderer(Config{BaseURL: "https://app.test", ThemesDir: themes, DefaultTheme: "default", TrackingEnabled: false}), failing, DispatcherConfig{
		EnableNewsletters: true, BatchSize: 10, RateLimitPerMinute: 10, AutoPauseThreshold: 100,
	})
	dispatcher.minute = "old"
	if err := dispatcher.DispatchBatch(ctx); err != nil {
		t.Fatal(err)
	}
	var nextAttempt sql.NullTime
	if err := db.QueryRow(sqldialect.Rebind(db, `SELECT next_attempt_at FROM escalated_newsletter_deliveries WHERE status='pending' AND attempt_count=1`)).Scan(&nextAttempt); err != nil {
		t.Fatal(err)
	}
	if !nextAttempt.Valid || time.Until(nextAttempt.Time) < 30*time.Second {
		t.Fatalf("expected retry backoff in the future, got %#v", nextAttempt)
	}
}

func TestTrackerOpenClickBounceComplaint(t *testing.T) {
	db, store, _ := newsletterTestDB(t)
	defer db.Close()
	ctx := context.Background()
	list := &models.NewsletterList{Name: "Static", Kind: models.NewsletterListStatic}
	_ = store.CreateList(ctx, list)
	cid := seedContact(t, db, "a@example.test", false)
	nid := seedNewsletter(t, db, list.ID, "sending")
	_ = store.InsertDelivery(ctx, &models.NewsletterDelivery{NewsletterID: nid, ContactID: cid, EmailAtSend: "a@example.test", Status: models.DeliverySent, TrackingToken: "tok"})
	tracker := NewNewsletterTracker(store, NewBounceSuppressionStore(store))
	tracker.RecordOpen(ctx, "tok")
	tracker.RecordOpen(ctx, "tok")
	tracker.RecordClick(ctx, "tok", "https://example.test")
	tracker.RecordClick(ctx, "tok", "https://example.test/2")
	var opened, clicked, clicks int
	_ = db.QueryRow(sqldialect.Rebind(db, `SELECT summary_opened, summary_clicked FROM escalated_newsletters WHERE id=?`), nid).Scan(&opened, &clicked)
	_ = db.QueryRow(sqldialect.Rebind(db, `SELECT clicks_count FROM escalated_newsletter_deliveries WHERE tracking_token='tok'`)).Scan(&clicks)
	if opened != 1 || clicked != 1 || clicks != 2 {
		t.Fatalf("bad counters opened=%d clicked=%d clicks=%d", opened, clicked, clicks)
	}
	reason := "bad"
	tracker.RecordBounce(ctx, "tok", "hard", &reason)
	suppressed, _ := NewBounceSuppressionStore(store).IsBounced(ctx, "A@EXAMPLE.TEST")
	if !suppressed {
		t.Fatal("bounce should suppress email")
	}
}

func TestSegmentResolverAllowlistsRules(t *testing.T) {
	db, store, _ := newsletterTestDB(t)
	defer db.Close()
	ctx := context.Background()
	seedContact(t, db, "a@example.test", false)
	resolver := NewContactSegmentResolver(store)
	count, err := resolver.CountMatches(ctx, map[string]any{"rules": []any{
		map[string]any{"field": "email", "op": "=", "value": "a@example.test"},
		map[string]any{"field": "email; DROP TABLE escalated_contacts; --", "op": "=", "value": "x"},
		map[string]any{"field": "name", "op": "IN (SELECT 1)", "value": "x"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("want one safe match, got %d", count)
	}
}

// A database that does not answer delays sending and clicks only briefly.
func TestLinkKeyGivesUpOnAStalledDatabase(t *testing.T) {
	db, store, _ := newsletterTestDB(t)
	defer db.Close()
	defer func(timeout, retry time.Duration) { linkKeyTimeout, linkKeyRetry = timeout, retry }(linkKeyTimeout, linkKeyRetry)
	linkKeyTimeout, linkKeyRetry = 50*time.Millisecond, time.Hour
	db.SetMaxOpenConns(1)
	busy, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	go func() { got <- store.LinkKey() }()
	select {
	case key := <-got:
		if key != nil {
			t.Errorf("a key without a database: %q", key)
		}
	case <-time.After(10 * time.Second):
		_ = busy.Close()
		t.Fatal("LinkKey waits for the database without end")
	}
	_ = busy.Close()
	if store.LinkKey() != nil {
		t.Error("tried again at once")
	}
	store.linkKeyAt = time.Time{}
	if len(store.LinkKey()) != 64 {
		t.Error("no key once the database answers")
	}
}

func TestLinkKeyFillsAnEmptySetting(t *testing.T) {
	for name, empty := range map[string]any{"empty": "", "null": nil} {
		t.Run(name, func(t *testing.T) {
			db, store, _ := newsletterTestDB(t)
			defer db.Close()
			ctx := context.Background()
			if err := store.SetSetting(ctx, "newsletter.link_key", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(sqldialect.Rebind(db, `UPDATE escalated_settings SET value = ? WHERE key = 'newsletter.link_key'`), empty); err != nil {
				t.Skipf("the column refuses it: %v", err)
			}
			key := string(store.LinkKey())
			saved, err := store.GetSetting(ctx, "newsletter.link_key")
			if err != nil || len(key) != 64 || saved != key {
				t.Errorf("key %q, saved %q, %v", key, saved, err)
			}
		})
	}
}

// failingPlan is a list whose second contact cannot get a delivery, and a
// scheduled newsletter for it that is due.
func failingPlan(t *testing.T, db *sql.DB, store *SQLStore) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := db.Exec(`CREATE UNIQUE INDEX one_mail ON escalated_newsletter_deliveries (email_at_send)`); err != nil {
		t.Fatal(err)
	}
	list := &models.NewsletterList{Name: "Blocked", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	other := seedNewsletter(t, db, list.ID, "sending")
	first := seedContact(t, db, "first@example.test", false)
	blocked := seedContact(t, db, "blocked@example.test", false)
	for _, id := range []int64{first, blocked} {
		if err := store.AddMember(ctx, list.ID, id, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.InsertDelivery(ctx, &models.NewsletterDelivery{NewsletterID: other, ContactID: blocked, EmailAtSend: "blocked@example.test", Status: models.DeliveryPending, TrackingToken: "waiting"}); err != nil {
		t.Fatal(err)
	}
	nid := seedNewsletter(t, db, list.ID, "scheduled")
	schedule(t, db, nid, time.Now().Add(-2*time.Hour))
	return nid
}

func schedule(t *testing.T, db *sql.DB, id int64, at time.Time) {
	t.Helper()
	if _, err := db.Exec(sqldialect.Rebind(db, `UPDATE escalated_newsletters SET scheduled_at = ? WHERE id = ?`), at, id); err != nil {
		t.Fatal(err)
	}
}

func newsletterState(t *testing.T, db *sql.DB, store *SQLStore, id int64) (status models.NewsletterStatus, deliveries int) {
	t.Helper()
	n, err := store.GetNewsletter(context.Background(), id)
	if err != nil || n == nil {
		t.Fatalf("newsletter: %v", err)
	}
	if err := db.QueryRow(sqldialect.Rebind(db, `SELECT COUNT(*) FROM escalated_newsletter_deliveries WHERE newsletter_id=?`), id).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	return n.Status, deliveries
}

func TestPlanStartsANewsletterWithAllItsDeliveriesOrNotAtAll(t *testing.T) {
	db, store, _ := newsletterTestDB(t)
	defer db.Close()
	ctx := context.Background()
	nid := failingPlan(t, db, store)
	planner := NewNewsletterPlanner(store, NewContactSegmentResolver(store), NewBounceSuppressionStore(store))
	n, err := store.GetNewsletter(ctx, nid)
	if err != nil {
		t.Fatal(err)
	}
	stale := *n

	if err := planner.Plan(ctx, n); err == nil {
		t.Fatal("no error")
	}
	if status, rows := newsletterState(t, db, store, nid); status != models.NewsletterScheduled || rows != 0 {
		t.Errorf("after an error: %s with %d deliveries", status, rows)
	}
	if _, err := db.Exec(`DROP INDEX one_mail`); err != nil {
		t.Fatal(err)
	}
	// Rescheduled or edited since it was read.
	for _, change := range []string{`scheduled_at = NULL`, `body_markdown = 'New'`, `target_list_id = (SELECT MAX(id) FROM escalated_newsletter_lists)`} {
		if _, err := db.Exec(`INSERT INTO escalated_newsletter_lists (name, kind) VALUES ('Other', 'static')`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(sqldialect.Rebind(db, `UPDATE escalated_newsletters SET `+change+` WHERE id = ?`), nid); err != nil {
			t.Fatal(err)
		}
		if err := planner.Plan(ctx, n); !errors.Is(err, ErrNewsletterChanged) {
			t.Errorf("%s: %v", change, err)
		}
		if status, rows := newsletterState(t, db, store, nid); status != models.NewsletterScheduled || rows != 0 {
			t.Errorf("%s: %s with %d deliveries", change, status, rows)
		}
		if err := store.UpdateNewsletter(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := planner.Plan(ctx, n); err != nil {
		t.Fatal(err)
	}
	// Another process that read it before does not plan it again.
	if err := planner.Plan(ctx, &stale); !errors.Is(err, ErrNewsletterChanged) {
		t.Errorf("planned twice: %v", err)
	}
	// Nor does the same caller, whatever has become of it.
	for _, status := range []models.NewsletterStatus{models.NewsletterPaused, models.NewsletterSent, models.NewsletterFailed, models.NewsletterSending} {
		if err := store.SetNewsletterStatus(ctx, nid, status, nil); err != nil {
			t.Fatal(err)
		}
		n.Status = status
		if err := planner.Plan(ctx, n); !errors.Is(err, ErrNewsletterChanged) {
			t.Errorf("planned while %s: %v", status, err)
		}
	}
	if status, rows := newsletterState(t, db, store, nid); status != models.NewsletterSending || rows != 2 {
		t.Errorf("planned: %s with %d deliveries", status, rows)
	}
}

func TestTickGoesOnAfterANewsletterThatCannotStart(t *testing.T) {
	db, store, themes := newsletterTestDB(t)
	defer db.Close()
	ctx := context.Background()
	failing := failingPlan(t, db, store)
	list := &models.NewsletterList{Name: "Fine", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMember(ctx, list.ID, seedContact(t, db, "fine@example.test", false), nil); err != nil {
		t.Fatal(err)
	}
	fine := seedNewsletter(t, db, list.ID, "scheduled")
	schedule(t, db, fine, time.Now().Add(-time.Hour))

	mailer := &fakeMailer{}
	planner := NewNewsletterPlanner(store, NewContactSegmentResolver(store), NewBounceSuppressionStore(store))
	dispatcher := NewNewsletterDispatcher(store, NewRenderer(Config{BaseURL: "https://app.test", ThemesDir: themes, DefaultTheme: "default"}), mailer, DispatcherConfig{EnableNewsletters: true})
	if err := NewWorker(store, planner, dispatcher, nil).Tick(ctx); err == nil {
		t.Error("the failure is not reported")
	}
	if status, _ := newsletterState(t, db, store, failing); status != models.NewsletterScheduled {
		t.Errorf("the failing newsletter is %s", status)
	}
	if status, _ := newsletterState(t, db, store, fine); status != models.NewsletterSent || mailer.sent != 2 {
		t.Errorf("the other newsletter is %s, %d mails sent, want 2 with the one that was waiting", status, mailer.sent)
	}
}

func TestClaimTakesADeliveryOfASendingNewsletterOnce(t *testing.T) {
	db, store, themes := newsletterTestDB(t)
	defer db.Close()
	ctx, now := context.Background(), time.Now()
	list := &models.NewsletterList{Name: "Static", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	contact := seedContact(t, db, "a@example.test", false)
	delivery := func(status string) int64 {
		t.Helper()
		d := &models.NewsletterDelivery{NewsletterID: seedNewsletter(t, db, list.ID, status), ContactID: contact, EmailAtSend: "a@example.test", Status: models.DeliveryPending, TrackingToken: status}
		if err := store.InsertDelivery(ctx, d); err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	paused, sending := delivery("paused"), delivery("sending")
	dispatcher := NewNewsletterDispatcher(store, NewRenderer(Config{ThemesDir: themes}), &fakeMailer{}, DispatcherConfig{EnableNewsletters: true})

	listed, err := dispatcher.claimable(ctx, 10, now)
	if err != nil || len(listed) != 1 || listed[0] != sending {
		t.Fatalf("listed %v, want only %d: %v", listed, sending, err)
	}
	// The other run tried it meanwhile, and it is to be tried again later.
	set := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(sqldialect.Rebind(db, q), args...); err != nil {
			t.Fatal(err)
		}
	}
	set(`UPDATE escalated_newsletter_deliveries SET next_attempt_at = ? WHERE id = ?`, now.Add(time.Hour), sending)
	if got, err := dispatcher.claimIDs(ctx, listed, now); err != nil || len(got) != 0 {
		t.Errorf("claimed before its next attempt %v: %v", got, err)
	}
	set(`UPDATE escalated_newsletter_deliveries SET next_attempt_at = NULL WHERE id = ?`, sending)

	// An error claims none.
	if testdb.Dialect(t) == "sqlite" {
		broken := delivery("sending-2")
		set(`UPDATE escalated_newsletters SET status = 'sending' WHERE status = 'sending-2'`)
		set(`CREATE TRIGGER broken BEFORE UPDATE ON escalated_newsletter_deliveries WHEN NEW.id = ` + fmt.Sprint(broken) + ` BEGIN SELECT RAISE(ABORT, 'broken'); END`)
		if got, err := dispatcher.claimIDs(ctx, []int64{sending, broken}, now); err == nil || len(got) != 0 {
			t.Errorf("after an error got %v: %v", got, err)
		}
		if d, err := store.GetDelivery(ctx, sending); err != nil || d.Status != models.DeliveryPending {
			t.Errorf("after an error the first is claimed: %+v %v", d, err)
		}
		set(`DROP TRIGGER broken`)
	}

	// Two runs that listed the same; the newsletter of the other was paused
	// since.
	listed = append(listed, paused)
	if got, err := dispatcher.claimIDs(ctx, listed, now); err != nil || len(got) != 1 || got[0] != sending {
		t.Errorf("first run got %v: %v", got, err)
	}
	if got, err := dispatcher.claimIDs(ctx, listed, now); err != nil || len(got) != 0 {
		t.Errorf("second run got %v: %v", got, err)
	}
}
