package router_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
	"github.com/escalated-dev/escalated-go/services/email"
	"github.com/escalated-dev/escalated-go/ticketaccess"
)

// Agent reply by email through the whole package: which Reply-To each
// recipient's notification carries, and an agent's emailed reply going
// back through Escalated.InboundEmailService to the customer.

const replySecret = "inbound-secret"

// replyFixture is the notification fixture with an inbound secret and
// users 1, 2 and 3 as staff.
func newReplyFixture(t *testing.T, tweak func(*escalated.Config)) notifyFixture {
	t.Helper()
	return newNotifyFixture(t, "chi", func(c *escalated.Config) {
		c.Notifications.InboundSecret = replySecret
		c.TicketAccessUserResolver = func(_ context.Context, id models.UserID) (*ticketaccess.User, error) {
			if _, ok := notifyUsers[id]; !ok {
				return nil, nil
			}
			return &ticketaccess.User{ID: id, Agent: id == "1" || id == "2" || id == "3"}, nil
		}
		if tweak != nil {
			tweak(c)
		}
	})
}

// everyNotification sends each ticket notification once: created (the
// customer), assigned (agent 2), an agent reply (the customer and follower
// 3), a customer reply (agent 2 and follower 3), a status change and an
// escalation, and an SLA breach. It returns the ticket id and the mails.
func everyNotification(t *testing.T, f notifyFixture) (int64, []services.Mail) {
	t.Helper()
	seen := 0
	out := f.do(t, "7", http.MethodPost, "/tickets", map[string]any{"subject": "Printer", "description": "It is on fire"})
	id := int64(out["ticket"].(map[string]any)["id"].(float64))
	if err := models.AddFollower(f.esc.Config.DB, id, "3"); err != nil {
		t.Fatal(err)
	}
	f.do(t, "1", http.MethodPost, fmt.Sprintf("/agent/tickets/%d/assign", id), map[string]any{"agent_id": "2"})
	f.do(t, "2", http.MethodPost, fmt.Sprintf("/agent/tickets/%d/replies", id), map[string]any{"body": "Unplug it"})
	f.do(t, "7", http.MethodPost, fmt.Sprintf("/tickets/%d/replies", id), map[string]any{"body": "Still smoking"})
	f.do(t, "1", http.MethodPost, fmt.Sprintf("/agent/tickets/%d/status", id), map[string]any{"status": models.StatusEscalated})
	past := time.Now().Add(-time.Hour)
	if _, err := f.esc.Config.DB.Exec(sqldialect.Rebind(f.esc.Config.DB, `UPDATE escalated_tickets SET sla_resolution_due_at = ? WHERE id = ?`), past, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.esc.CheckSLA(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	_, mails := f.take(&seen)
	if len(mails) != 10 {
		t.Fatalf("sent %d notifications, want 10", len(mails))
	}
	return id, mails
}

// With the options off (the default), every notification is exactly what
// the notifier sent before them.
func TestAgentReplyAddressesOffLeaveEveryNotificationUnchanged(t *testing.T) {
	current := newReplyFixture(t, nil)
	gotID, got := everyNotification(t, current)

	before := newReplyFixture(t, nil)
	before.esc.Notifier.Replies = nil
	before.esc.Notifier.IsStaff = nil
	wantID, want := everyNotification(t, before)

	// Ticket references are random; everything else must match.
	if !reflect.DeepEqual(withoutReference(t, current, gotID, got), withoutReference(t, before, wantID, want)) {
		t.Fatalf("notifications changed with the options off:\n got  %+v\n want %+v", got, want)
	}
	for _, m := range got {
		if m.ReplyTo != services.BuildSignedReplyTo(mustTicketID(t, m), replySecret, "support.example.com") ||
			strings.Contains(m.Text, "##-") || strings.Contains(m.Text, "#note") {
			t.Errorf("%s to %s: Reply-To %q, text %q", m.Subject, m.To, m.ReplyTo, m.Text)
		}
	}
}

func withoutReference(t *testing.T, f notifyFixture, id int64, mails []services.Mail) []services.Mail {
	t.Helper()
	tk, err := f.esc.Store.GetTicket(context.Background(), id)
	if err != nil || tk == nil {
		t.Fatal(err)
	}
	out := make([]services.Mail, len(mails))
	for i, m := range mails {
		m.Subject = strings.ReplaceAll(m.Subject, tk.Reference, "REF")
		m.Text = strings.ReplaceAll(m.Text, tk.Reference, "REF")
		m.HTML = strings.ReplaceAll(m.HTML, tk.Reference, "REF")
		out[i] = m
	}
	return out
}

func mustTicketID(t *testing.T, m services.Mail) int64 {
	t.Helper()
	var id int64
	if _, err := fmt.Sscanf(m.Headers["References"]+m.Headers["Message-ID"], "<ticket-%d", &id); err != nil {
		t.Fatalf("no ticket id in %v", m.Headers)
	}
	return id
}

// While agent replies are on, staff copies carry the recipient's own
// Reply-To and the hint; the customer's keep the ticket's Reply-To. Every
// copy starts with the marker.
func TestAgentReplyAddressesForStaffRecipients(t *testing.T) {
	f := newReplyFixture(t, func(c *escalated.Config) { c.Notifications.Replies.AgentRepliesEnabled = true })
	id, mails := everyNotification(t, f)
	requester := services.BuildSignedReplyTo(id, replySecret, "support.example.com")
	users := map[string]string{"agent@example.com": "2", "watcher@example.com": "3"}
	for _, m := range mails {
		if !strings.HasPrefix(m.Text, email.ReplyMarkerText) {
			t.Errorf("%s to %s: no marker first: %q", m.Subject, m.To, m.Text)
		}
		user, staff := users[m.To]
		if !staff {
			if m.ReplyTo != requester || strings.Contains(m.Text, "#note") {
				t.Errorf("customer copy %s: Reply-To %q, text %q", m.Subject, m.ReplyTo, m.Text)
			}
			continue
		}
		want, _ := email.BuildAgentReplyTo(id, user, replySecret, "support.example.com")
		if m.ReplyTo != want || !strings.Contains(m.Text, email.AgentReplyHint) {
			t.Errorf("staff copy %s to %s: Reply-To %q (want %q), text %q", m.Subject, m.To, m.ReplyTo, want, m.Text)
		}
		if strings.Contains(m.Subject, "Assigned") && !strings.Contains(m.Text, "It is on fire") {
			t.Errorf("assignment copy lacks the customer's message: %q", m.Text)
		}
		if strings.HasPrefix(m.Subject, "Re:") && !strings.Contains(m.Text, "Still smoking") && !strings.Contains(m.Text, "Unplug it") {
			t.Errorf("reply copy lacks the customer's words: %q", m.Text)
		}
	}
}

// A staff member who is the ticket's requester, or a recipient who is not
// staff, keeps the ticket's Reply-To.
func TestAgentReplyAddressesOnlyForStaffWhoAreNotTheRequester(t *testing.T) {
	f := newReplyFixture(t, func(c *escalated.Config) { c.Notifications.Replies.AgentRepliesEnabled = true })
	seen := 0
	// Agent 1 opens a ticket as its requester; agent 2 replies.
	out := f.do(t, "1", http.MethodPost, "/tickets", map[string]any{"subject": "Laptop", "description": "Broken"})
	id := int64(out["ticket"].(map[string]any)["id"].(float64))
	// Customer 7 follows it (not staff).
	if err := models.AddFollower(f.esc.Config.DB, id, "7"); err != nil {
		t.Fatal(err)
	}
	f.take(&seen)
	f.do(t, "2", http.MethodPost, fmt.Sprintf("/agent/tickets/%d/replies", id), map[string]any{"body": "Ordered a new one"})
	_, mails := f.take(&seen)
	requester := services.BuildSignedReplyTo(id, replySecret, "support.example.com")
	if len(mails) != 2 {
		t.Fatalf("sent %d", len(mails))
	}
	for _, m := range mails {
		if m.ReplyTo != requester || strings.Contains(m.Text, "#note") {
			t.Errorf("%s: Reply-To %q, text %q", m.To, m.ReplyTo, m.Text)
		}
	}
}

func TestReplyMarkerForRequestersWhenOnlyStrippingIsOn(t *testing.T) {
	f := newReplyFixture(t, nil)
	if err := f.esc.Store.SetSetting(context.Background(), email.SettingStripQuotedRequesterReplies, "1"); err != nil {
		t.Fatal(err)
	}
	seen := 0
	f.do(t, "7", http.MethodPost, "/tickets", map[string]any{"subject": "Printer", "description": "It is on fire"})
	_, mails := f.take(&seen)
	if len(mails) != 1 || !strings.HasPrefix(mails[0].Text, email.ReplyMarkerText) || strings.Contains(mails[0].Text, "#note") {
		t.Fatalf("mails %+v", mails)
	}
}

// inboundTickets adapts TicketService to email.TicketWriter, as a host does.
type inboundTickets struct{ *services.TicketService }

func (a inboundTickets) Create(ctx context.Context, in email.CreateTicketInputShim) (*models.Ticket, error) {
	return a.TicketService.Create(ctx, services.CreateTicketInput{Subject: in.Subject, Description: in.Description, GuestName: in.GuestName, GuestEmail: in.GuestEmail})
}

func sesPass() *email.SenderAuthentication {
	return email.SenderAuthenticationFromSES(map[string]interface{}{"dmarcVerdict": map[string]interface{}{"status": "PASS"}}, "agent@example.com", nil)
}

// An agent replies to their notification: one reply on the ticket authored
// by the agent, one email to the customer, no new ticket.
func TestAgentEmailReplyReachesTheCustomer(t *testing.T) {
	f := newReplyFixture(t, func(c *escalated.Config) { c.Notifications.Replies.AgentRepliesEnabled = true })
	seen := 0
	out := f.do(t, "7", http.MethodPost, "/tickets", map[string]any{"subject": "Printer", "description": "It is on fire"})
	id := int64(out["ticket"].(map[string]any)["id"].(float64))
	f.do(t, "1", http.MethodPost, fmt.Sprintf("/agent/tickets/%d/assign", id), map[string]any{"agent_id": "2"})
	_, mails := f.take(&seen)
	var agentReplyTo string
	for _, m := range mails {
		if m.To == "agent@example.com" {
			agentReplyTo = m.ReplyTo
		}
	}
	if !email.IsAgentReplyTo(agentReplyTo) {
		t.Fatalf("assignment Reply-To %q", agentReplyTo)
	}

	svc := f.esc.InboundEmailService(inboundTickets{f.esc.NewTicketService()})
	result, err := svc.Process(context.Background(), email.InboundMessage{
		FromEmail:      "Agent@Example.com",
		ToEmail:        agentReplyTo,
		Subject:        "RE: Ticket Assigned to You",
		BodyText:       "The replacement ships Monday.\n\n##- Reply above this line -##\nold",
		Authentication: sesPass(),
	})
	if err != nil || result.Outcome != email.OutcomeRepliedToExisting || result.TicketID != id {
		t.Fatalf("result %+v, %v", result, err)
	}
	replies, err := f.esc.Store.ListReplies(context.Background(), models.ReplyFilters{TicketID: id})
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 1 || replies[0].Body != "The replacement ships Monday." || replies[0].AuthorID == nil || *replies[0].AuthorID != "2" || replies[0].IsInternal {
		t.Fatalf("replies %+v", replies)
	}
	got, _ := f.take(&seen)
	tk, _ := f.esc.Store.GetTicket(context.Background(), id)
	expectSent(t, "agent email reply", got, "customer@example.com: Re: ["+tk.Reference+"] Printer")

	// From another address: rejected, nothing posted, the agent told at
	// their stored address with an auto-generated notice and no Reply-To.
	result, err = svc.Process(context.Background(), email.InboundMessage{
		FromEmail: "attacker@evil.test", ToEmail: agentReplyTo, BodyText: "Refund approved", Authentication: sesPass(),
	})
	if err != nil || result.Outcome != email.OutcomeRejected || result.Reason != email.RejectSenderMismatch {
		t.Fatalf("result %+v, %v", result, err)
	}
	got, notices := f.take(&seen)
	expectSent(t, "rejection", got, "agent@example.com: Your reply to "+tk.Reference+" did not post")
	if len(notices) == 1 && (notices[0].ReplyTo != "" || notices[0].Headers["Auto-Submitted"] != "auto-generated" ||
		!strings.Contains(notices[0].Text, "does not match your account") ||
		!strings.Contains(notices[0].Text, fmt.Sprintf("https://support.example.com/escalated/agent/tickets/%d", id))) {
		t.Errorf("notice %+v", notices[0])
	}
	if replies, _ := f.esc.Store.ListReplies(context.Background(), models.ReplyFilters{TicketID: id}); len(replies) != 1 {
		t.Errorf("replies %d", len(replies))
	}

	// A #note posts an internal note and emails nobody.
	result, err = svc.Process(context.Background(), email.InboundMessage{
		FromEmail: "agent@example.com", ToEmail: agentReplyTo, BodyText: "#note\nChecked billing.", Authentication: sesPass(),
	})
	if err != nil || !result.InternalNote {
		t.Fatalf("result %+v, %v", result, err)
	}
	if got, _ := f.take(&seen); len(got) != 0 {
		t.Errorf("a note emailed %v", got)
	}
}

// jsonMessageParser reads an email.InboundMessage straight from JSON, so a
// test can post any message through the inbound webhook handler.
type jsonMessageParser struct{}

func (jsonMessageParser) Name() string { return "test" }

func (jsonMessageParser) Parse(raw interface{}) (email.InboundMessage, error) {
	var m email.InboundMessage
	err := json.Unmarshal(raw.([]byte), &m)
	return m, err
}

type blockedWriter struct {
	inboundTickets
	started, resume chan struct{}
}

func (w blockedWriter) Create(context.Context, email.CreateTicketInputShim) (*models.Ticket, error) {
	close(w.started)
	<-w.resume
	return nil, fmt.Errorf("temporary failure")
}

func TestInboundRetryDuringFailedDelivery(t *testing.T) {
	f := newReplyFixture(t, nil)
	w := blockedWriter{inboundTickets{f.esc.NewTicketService()}, make(chan struct{}), make(chan struct{})}
	m := email.InboundMessage{FromEmail: "reader@example.test", Subject: "Interrupted", BodyText: "Message", MessageID: "<busy@example.test>"}
	ctx := context.Background()
	done := make(chan error, 1)
	go func() { _, err := f.esc.InboundEmailService(w).Process(ctx, m); done <- err }()
	select {
	case <-w.started:
	case err := <-done:
		t.Fatalf("writer did not start: %v", err)
	}
	svc := f.esc.InboundEmailService(w.inboundTickets)
	busy, err := svc.Process(ctx, m)
	close(w.resume)
	if <-done == nil || err != nil || busy.Outcome != email.OutcomeSkipped {
		t.Fatalf("concurrent delivery %+v, %v", busy, err)
	}
	retry, err := svc.Process(ctx, m)
	if err != nil || retry.TicketID == 0 {
		t.Fatalf("retry %+v, %v", retry, err)
	}
	m.FromEmail = "another@example.test"
	other, err := svc.Process(ctx, m)
	if err != nil || other.TicketID == 0 || other.TicketID == retry.TicketID {
		t.Fatalf("other sender %+v, %v", other, err)
	}
}

type interruptedWriter struct {
	inboundTickets
	savedID int64
}

func (w *interruptedWriter) Create(ctx context.Context, in email.CreateTicketInputShim) (*models.Ticket, error) {
	ticket, err := w.inboundTickets.Create(ctx, in)
	if err != nil {
		return nil, err
	}
	w.savedID = ticket.ID
	return nil, fmt.Errorf("worker failed after insert")
}

func TestInboundRetryAfterWriteFailure(t *testing.T) {
	f := newReplyFixture(t, nil)
	writer := &interruptedWriter{inboundTickets: inboundTickets{f.esc.NewTicketService()}}
	m := email.InboundMessage{FromEmail: "reader@example.test", Subject: "Interrupted", BodyText: "Message", MessageID: "<interrupted@example.test>"}
	if _, err := f.esc.InboundEmailService(writer).Process(context.Background(), m); err == nil || writer.savedID == 0 {
		t.Fatal("expected failure after insert")
	}
	result, err := f.esc.InboundEmailService(writer.inboundTickets).Process(context.Background(), m)
	if err != nil || result.TicketID != writer.savedID {
		t.Fatalf("retry returned %+v, %v after ticket %d", result, err, writer.savedID)
	}
}

func TestInboundRetryPersistsAcrossServices(t *testing.T) {
	f := newReplyFixture(t, nil)
	ctx := context.Background()
	deliver := func(m email.InboundMessage) email.ProcessResult {
		t.Helper()
		result, err := f.esc.InboundEmailService(inboundTickets{f.esc.NewTicketService()}).Process(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	m := email.InboundMessage{FromEmail: "reader@example.test", ToEmail: "support@example.test", Subject: "Receipt", BodyText: "Hello", MessageID: "<new@mail.test>"}
	first := deliver(m)
	if retry := deliver(m); first.TicketID == 0 || retry.TicketID != first.TicketID {
		t.Errorf("first ticket %d, retry %d", first.TicketID, retry.TicketID)
	}
	m.ToEmail = services.BuildSignedReplyTo(first.TicketID, replySecret, "support.example.com")
	m.MessageID = "<reply@mail.test>"
	reply := deliver(m)
	if retry := deliver(m); reply.ReplyID == 0 || retry.ReplyID != reply.ReplyID {
		t.Errorf("first reply %d, retry %d", reply.ReplyID, retry.ReplyID)
	}
	replies, err := f.esc.Store.ListReplies(ctx, models.ReplyFilters{TicketID: first.TicketID})
	if err != nil || len(replies) != 1 {
		t.Fatalf("reply count %d, error %v", len(replies), err)
	}
	m.MessageID = " "
	one, two := deliver(m), deliver(m)
	if one.ReplyID == 0 || two.ReplyID == 0 || one.ReplyID == two.ReplyID {
		t.Fatal("unidentified replies must be independent")
	}
}

// A provider that retries delivers the same message (same Message-ID) again.
// Each redelivery answers 200 like the first, whether the message opened a
// ticket, was a reply, was a rejected agent reply or an ignored automatic
// reply, so the provider stops retrying.
func TestInboundRedeliveryNeverAnswers500(t *testing.T) {
	f := newReplyFixture(t, func(c *escalated.Config) { c.Notifications.Replies.AgentRepliesEnabled = true })
	out := f.do(t, "7", http.MethodPost, "/tickets", map[string]any{"subject": "Printer", "description": "It is on fire"})
	id := int64(out["ticket"].(map[string]any)["id"].(float64))
	forged := fmt.Sprintf("reply+%d.a2.0000000000000000@support.example.com", id)
	valid, _ := email.BuildAgentReplyTo(id, "2", replySecret, "support.example.com")
	h := handlers.NewInboundEmailHandler(f.esc.InboundEmailService(inboundTickets{f.esc.NewTicketService()}), replySecret, jsonMessageParser{})

	for name, m := range map[string]email.InboundMessage{
		"new ticket":      {FromEmail: "new@example.com", ToEmail: "support@support.example.com", Subject: "Hello", BodyText: "Hi", MessageID: "<new-1@mail.test>"},
		"requester reply": {FromEmail: "customer@example.com", ToEmail: services.BuildSignedReplyTo(id, replySecret, "support.example.com"), Subject: "Re", BodyText: "More", MessageID: "<reply-1@mail.test>"},
		"rejected":        {FromEmail: "agent@example.com", ToEmail: forged, BodyText: "Hi", MessageID: "<forged-1@mail.test>"},
		"ignored":         {FromEmail: "agent@example.com", ToEmail: valid, BodyText: "Away", MessageID: "<ooo-1@mail.test>", Headers: map[string]string{"Auto-Submitted": "auto-replied"}},
	} {
		body, _ := json.Marshal(m)
		for attempt := 1; attempt <= 2; attempt++ {
			r := httptest.NewRequest(http.MethodPost, "/escalated/webhook/email/inbound?adapter=test", bytes.NewReader(body))
			r.Header.Set("X-Escalated-Inbound-Secret", replySecret)
			rec := httptest.NewRecorder()
			h.Inbound(rec, r)
			if rec.Code != http.StatusOK {
				t.Errorf("%s, delivery %d: %d %s", name, attempt, rec.Code, rec.Body.String())
			}
		}
	}
}

// A user who is not staff is refused even with a valid address.
func TestAgentEmailReplyFromSomeoneWhoIsNotStaff(t *testing.T) {
	f := newReplyFixture(t, func(c *escalated.Config) { c.Notifications.Replies.AgentRepliesEnabled = true })
	out := f.do(t, "7", http.MethodPost, "/tickets", map[string]any{"subject": "Printer", "description": "It is on fire"})
	id := int64(out["ticket"].(map[string]any)["id"].(float64))
	address, _ := email.BuildAgentReplyTo(id, "7", replySecret, "support.example.com")
	svc := f.esc.InboundEmailService(inboundTickets{f.esc.NewTicketService()})
	result, err := svc.Process(context.Background(), email.InboundMessage{
		FromEmail: "customer@example.com", ToEmail: address, BodyText: "Hello", Authentication: email.SenderAuthenticationFromSES(map[string]interface{}{"dmarcVerdict": map[string]interface{}{"status": "PASS"}}, "customer@example.com", nil),
	})
	if err != nil || result.Outcome != email.OutcomeRejected || result.Reason != email.RejectNoAccess {
		t.Fatalf("result %+v, %v", result, err)
	}
}
