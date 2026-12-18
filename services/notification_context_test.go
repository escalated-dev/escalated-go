package services

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/models"
)

type hostKey struct{}

func TestTicketMailOnlyAfterChatEnds(t *testing.T) {
	mailer := &ctxMailer{}
	n := &Notifier{
		Mailer: mailer,
		Sync:   true,
		UserEmail: func(_ context.Context, id models.UserID) (string, error) {
			return string(id) + "@example.test", nil
		},
	}
	channel := models.ChannelChat
	customer, agent := models.UserID("1"), models.UserID("2")
	ticket := &models.Ticket{ID: 1, Reference: "CHAT-1", Channel: &channel, Status: models.StatusLive, RequesterID: &customer, AssignedTo: &agent}
	n.TicketCreated(ticket)
	n.ReplyCreated(ticket, &models.Reply{ID: 1, AuthorID: &customer, Body: "Hello"})
	n.ReplyCreated(ticket, &models.Reply{ID: 2, AuthorID: &agent, Body: "Hi"})
	if len(mailer.sent) != 0 {
		t.Fatalf("unexpected chat emails: %v", mailer.sent)
	}

	ended := time.Now()
	ticket.ChatEndedAt = &ended
	n.ReplyCreated(ticket, &models.Reply{ID: 3, AuthorID: &agent, Body: "Follow up"})
	if len(mailer.sent) != 1 {
		t.Fatalf("expected one follow-up, got %v", mailer.sent)
	}
}

// ctxMailer records, for each message, the host value its context carried
// and whether the context was already cancelled.
type ctxMailer struct {
	mu    sync.Mutex
	sent  []string
	hosts []any
	errs  []error
	done  chan struct{}
}

func (m *ctxMailer) SendMail(ctx context.Context, msg Mail) error {
	m.mu.Lock()
	m.sent = append(m.sent, msg.Subject)
	m.hosts = append(m.hosts, ctx.Value(hostKey{}))
	m.errs = append(m.errs, ctx.Err())
	m.mu.Unlock()
	if m.done != nil {
		m.done <- struct{}{}
	}
	return nil
}

// Notifications run under the context of the change that caused them: the
// host's values reach UserEmail and the Mailer, for every notification the
// ticket service sends.
func TestNotificationsCarryTheCallersContext(t *testing.T) {
	db := testdb.Open(t)
	s := testdb.Store(t, db)
	mailer := &ctxMailer{}
	var lookups []any
	var lookupsMu sync.Mutex
	ts := NewTicketService(s)
	ts.Notifications = &Notifier{
		Mailer: mailer,
		Sync:   true,
		UserEmail: func(ctx context.Context, id models.UserID) (string, error) {
			lookupsMu.Lock()
			lookups = append(lookups, ctx.Value(hostKey{}))
			lookupsMu.Unlock()
			return "user-" + string(id) + "@example.com", nil
		},
	}
	ctx := context.WithValue(context.Background(), hostKey{}, "app")

	requester := models.UserID("7")
	tk, err := ts.Create(ctx, CreateTicketInput{Subject: "Printer", Description: "Jammed", RequesterID: &requester})
	if err != nil {
		t.Fatal(err)
	}
	agent := models.UserID("2")
	if err := ts.Assign(ctx, tk.ID, agent, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.AddReply(ctx, tk.ID, "On it", nil, &agent, false); err != nil {
		t.Fatal(err)
	}
	if err := ts.ChangeStatus(ctx, tk.ID, models.StatusEscalated, &agent); err != nil {
		t.Fatal(err)
	}

	mailer.mu.Lock()
	defer mailer.mu.Unlock()
	// created (requester), assigned, reply (requester), status (requester),
	// escalated (assignee).
	if len(mailer.sent) < 5 {
		t.Fatalf("sent %d notifications, want at least 5: %v", len(mailer.sent), mailer.sent)
	}
	for i, host := range mailer.hosts {
		if host != "app" {
			t.Errorf("%q was sent without the caller's context (value %v)", mailer.sent[i], host)
		}
	}
	lookupsMu.Lock()
	defer lookupsMu.Unlock()
	if len(lookups) == 0 {
		t.Fatal("no recipient lookups")
	}
	for _, host := range lookups {
		if host != "app" {
			t.Errorf("a UserEmail lookup ran without the caller's context (value %v)", host)
		}
	}
}

// Notifications sent in the background keep the caller's values but not its
// cancellation: the request may have finished by the time they go out.
func TestBackgroundNotificationsOutliveTheRequest(t *testing.T) {
	mailer := &ctxMailer{done: make(chan struct{}, 1)}
	n := &Notifier{Mailer: mailer}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), hostKey{}, "app"))
	cancel()
	guest := "guest@example.com"
	n.TicketCreatedContext(ctx, &models.Ticket{ID: 1, Reference: "ESC-1", Subject: "Hi", GuestEmail: &guest})
	select {
	case <-mailer.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the notification was not sent")
	}
	mailer.mu.Lock()
	defer mailer.mu.Unlock()
	if mailer.hosts[0] != "app" || mailer.errs[0] != nil {
		t.Fatalf("value %v, err %v: want the caller's values without its cancellation", mailer.hosts[0], mailer.errs[0])
	}
}

// The methods without a context still send, under context.Background().
func TestTheContextFreeNotifierMethodsStillSend(t *testing.T) {
	mailer := &ctxMailer{}
	n := &Notifier{Mailer: mailer, Sync: true}
	guest := "guest@example.com"
	n.TicketCreated(&models.Ticket{ID: 1, Reference: "ESC-1", Subject: "Hi", GuestEmail: &guest})
	if len(mailer.sent) != 1 || mailer.hosts[0] != nil {
		t.Fatalf("sent %v with values %v", mailer.sent, mailer.hosts)
	}
}
