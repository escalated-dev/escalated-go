package escalated

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services/newsletter"
)

type countingNewsletterMailer struct {
	mu   sync.Mutex
	sent []string
}

func (m *countingNewsletterMailer) SendNewsletter(_ context.Context, msg NewsletterMail) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, msg.To)
	return nil
}

func (m *countingNewsletterMailer) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent)
}

// DispatchNewsletters sends what is due once and returns, for a host's own
// scheduler; calls on one instance share the per-minute rate limit.
func TestDispatchNewslettersRunsOnce(t *testing.T) {
	themes := t.TempDir()
	if err := os.WriteFile(filepath.Join(themes, "default.html"), []byte(`<!doctype html><body>{{.Body}}</body>`), 0o600); err != nil {
		t.Fatal(err)
	}
	mailer := &countingNewsletterMailer{}
	esc := newSchedulerTestInstance(t, func(c *Config) {
		c.EnableNewsletters = true
		c.NewsletterMailer = mailer
		c.Newsletters.ThemesDir = themes
		c.Newsletters.BaseURL = "https://app.test"
		c.Newsletters.TrackingEnabled = false
		c.Newsletters.RateLimitPerMinute = 1
	})
	ctx := context.Background()
	db := esc.Config.DB
	store := newsletter.NewSQLStore(db, testdb.Prefix, testdb.Dialect(t))
	list := &models.NewsletterList{Name: "Static", Kind: models.NewsletterListStatic}
	if err := store.CreateList(ctx, list); err != nil {
		t.Fatal(err)
	}
	res, err := sqldialect.ExecInsert(db, `INSERT INTO escalated_newsletters (subject, from_email, target_list_id, status, created_at, updated_at) VALUES ('Hello', 'from@example.test', ?, 'sending', ?, ?)`, list.ID, time.Now(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	newsletterID, _ := res.LastInsertId()
	for i, email := range []string{"a@example.test", "b@example.test"} {
		res, err := sqldialect.ExecInsert(db, `INSERT INTO escalated_contacts (email, metadata, created_at, updated_at) VALUES (?, '{}', ?, ?)`, email, time.Now(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		contactID, _ := res.LastInsertId()
		if err := store.InsertDelivery(ctx, &models.NewsletterDelivery{NewsletterID: newsletterID, ContactID: contactID, EmailAtSend: email, Status: models.DeliveryPending, TrackingToken: "token-" + string(rune('a'+i))}); err != nil {
			t.Fatal(err)
		}
	}

	minute := time.Now().Truncate(time.Minute)
	if err := esc.DispatchNewsletters(ctx); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if got := mailer.count(); got != 1 {
		t.Fatalf("first run sent %d, want 1 (rate limit 1 a minute)", got)
	}
	if err := esc.DispatchNewsletters(ctx); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	sameMinute := time.Now().Truncate(time.Minute).Equal(minute)
	if got := mailer.count(); got != 1 && sameMinute {
		t.Fatalf("a second run in the same minute sent %d in all, want 1: the runs share the rate limit", got)
	}
	if esc.running() != 0 {
		t.Fatal("DispatchNewsletters left a runner behind")
	}
}

func TestDispatchNewslettersDoesNothingWhileNewslettersAreOff(t *testing.T) {
	mailer := &countingNewsletterMailer{}
	esc := newSchedulerTestInstance(t, func(c *Config) { c.NewsletterMailer = mailer })
	if err := esc.DispatchNewsletters(context.Background()); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if mailer.count() != 0 {
		t.Fatal("sent newsletters while they are off")
	}
}
