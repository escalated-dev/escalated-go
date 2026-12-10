package email

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/escalated-dev/escalated-go/models"
)

// Port of escalated-laravel's AgentEmailReplyTest and ReopenOnEmailReplyTest:
// a staff member answers a notification from their own mailbox and the
// reply posts on the ticket as them.

type mapSettings map[string]string

func (m mapSettings) GetSetting(_ context.Context, key string) (string, error) { return m[key], nil }

type fakeDirectory struct {
	emails  map[models.UserID]string
	staff   map[models.UserID]bool
	noNotes map[models.UserID]bool
}

func (d *fakeDirectory) UserEmail(_ context.Context, id models.UserID) (string, error) {
	return d.emails[id], nil
}

func (d *fakeDirectory) CanReply(_ context.Context, id models.UserID, _ *models.Ticket, internal bool) (bool, error) {
	if internal && d.noNotes[id] {
		return false, nil
	}
	return d.staff[id], nil
}

type fakeNotices struct{ sent []AgentReplyRejection }

func (f *fakeNotices) AgentReplyRejected(_ context.Context, n AgentReplyRejection) error {
	f.sent = append(f.sent, n)
	return nil
}

func (f *fakeNotices) to(address string) int {
	n := 0
	for _, s := range f.sent {
		if s.To == address {
			n++
		}
	}
	return n
}

const (
	agentSecret = "test-secret"
	agentDomain = "support.example.com"
)

type agentFixture struct {
	svc      *InboundEmailService
	writer   *fakeTicketWriter
	ticket   *models.Ticket
	settings mapSettings
	config   *ReplySettings
	dir      *fakeDirectory
	notices  *fakeNotices
}

func newAgentFixture(t *testing.T) *agentFixture {
	t.Helper()
	requester := models.UserID("100")
	requesterType := "User"
	ticket := &models.Ticket{ID: 42, Reference: "ESC-00042", Subject: "Printer on fire", Status: models.StatusOpen, RequesterType: &requesterType, RequesterID: &requester}
	lookup := &fakeTicketLookup{ticketsByID: map[int64]*models.Ticket{42: ticket}, ticketsByRef: map[string]*models.Ticket{}}
	writer := &fakeTicketWriter{}
	settings := mapSettings{}
	config := &ReplySettings{Store: settings, Config: ReplyConfig{
		AgentRepliesEnabled: true,
		// The authserv-id dmarcPass writes: our own receiving server.
		AgentRepliesTrustedAuthservIDs: []string{"mx.support.example.com"},
	}}
	dir := &fakeDirectory{
		emails: map[models.UserID]string{"7": "dana@example.com", "8": "other@example.com", "100": "sam@customer.test"},
		staff:  map[models.UserID]bool{"7": true, "8": true},
	}
	notices := &fakeNotices{}
	svc := NewInboundEmailService(NewInboundRouter(lookup, agentDomain, agentSecret), writer).
		WithReplySettings(config).
		WithAgentReplies(AgentReplies{Directory: dir, Notifier: notices})
	return &agentFixture{svc: svc, writer: writer, ticket: ticket, settings: settings, config: config, dir: dir, notices: notices}
}

func dmarcPass() *SenderAuthentication {
	return ParseAuthenticationResults("mx.support.example.com; dmarc=pass header.from=example.com")
}

func agentAddress(ticketID int64, userID string) string {
	address, _ := BuildAgentReplyTo(ticketID, userID, agentSecret, agentDomain)
	return address
}

func agentEmail(to string, tweak func(*InboundMessage)) InboundMessage {
	m := InboundMessage{
		FromEmail:      "dana@example.com",
		FromName:       "Dana Agent",
		ToEmail:        to,
		Subject:        "RE: [ESC-00042] Printer on fire",
		BodyText:       "The replacement ships Monday.",
		Authentication: dmarcPass(),
	}
	if tweak != nil {
		tweak(&m)
	}
	return m
}

func (f *agentFixture) process(t *testing.T, m InboundMessage) ProcessResult {
	t.Helper()
	result, err := f.svc.Process(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (f *agentFixture) expectRejected(t *testing.T, result ProcessResult, reason string) {
	t.Helper()
	if result.Outcome != OutcomeRejected || result.Reason != reason {
		t.Fatalf("outcome %s reason %q, want rejected %q", result.Outcome, result.Reason, reason)
	}
	if len(f.writer.replyCalls) != 0 || len(f.writer.createCalls) != 0 {
		t.Fatalf("posted %d replies, created %d tickets", len(f.writer.replyCalls), len(f.writer.createCalls))
	}
}

func TestAgentReplyPostsOnTheTicketAsTheAgent(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail(agentAddress(42, "7"), nil))
	if result.Outcome != OutcomeRepliedToExisting || result.TicketID != 42 || result.ReplyID != 202 || result.InternalNote {
		t.Fatalf("result %+v", result)
	}
	if len(f.writer.replyCalls) != 1 || len(f.writer.createCalls) != 0 {
		t.Fatalf("replies %d, tickets %d", len(f.writer.replyCalls), len(f.writer.createCalls))
	}
	call := f.writer.replyCalls[0]
	if call.ticketID != 42 || call.body != "The replacement ships Monday." || call.internal ||
		call.authorType == nil || *call.authorType != "User" || call.authorID == nil || *call.authorID != "7" {
		t.Errorf("reply %+v", call)
	}
	if len(f.notices.sent) != 0 {
		t.Errorf("notices %v", f.notices.sent)
	}
}

func TestAgentReplyFoundInDeliveredTo(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail("support@support.example.com", func(m *InboundMessage) {
		m.Headers = map[string]string{"Delivered-To": agentAddress(42, "7")}
	}))
	if result.Outcome != OutcomeRepliedToExisting || len(f.writer.replyCalls) != 1 {
		t.Fatalf("result %+v", result)
	}
}

func TestAgentWritingToTheRequesterAddressKeepsTodaysPath(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail(BuildReplyTo(42, agentSecret, agentDomain), nil))
	if result.Outcome != OutcomeCreatedNew || len(f.writer.createCalls) != 1 || len(f.writer.replyCalls) != 0 {
		t.Fatalf("result %+v", result)
	}
}

func TestAgentReplyFromAnotherAddressIsRejectedAndTheAgentTold(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.FromEmail = "attacker@evil.test" }))
	f.expectRejected(t, result, RejectSenderMismatch)
	if f.notices.to("dana@example.com") != 1 || f.notices.to("attacker@evil.test") != 0 {
		t.Errorf("notices %v", f.notices.sent)
	}
}

func TestAgentReplyFailingDMARCIsRejected(t *testing.T) {
	f := newAgentFixture(t)
	failed := ParseAuthenticationResults("mx.support.example.com; spf=fail smtp.mailfrom=example.com; dkim=none; dmarc=fail header.from=example.com")
	result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.Authentication = failed }))
	f.expectRejected(t, result, RejectNotAuthenticated)
	if f.notices.to("dana@example.com") != 1 {
		t.Errorf("notices %v", f.notices.sent)
	}
}

func TestAgentReplyWithNoResultsIsRejected(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.Authentication = nil }))
	f.expectRejected(t, result, RejectNotAuthenticated)
}

func TestAgentReplyHeaderResultsWithoutTrustedIDsAreNotConfigured(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.AgentRepliesTrustedAuthservIDs = nil
	result := f.process(t, agentEmail(agentAddress(42, "7"), nil))
	f.expectRejected(t, result, RejectAuthenticationNotConfigured)
	if len(f.notices.sent) != 1 || f.notices.sent[0].Reason != RejectAuthenticationNotConfigured {
		t.Errorf("notices %v", f.notices.sent)
	}
}

func TestAgentReplyTrustedIDFromTheSettingsPage(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.AgentRepliesTrustedAuthservIDs = nil
	f.settings[SettingAgentRepliesTrustedAuthservIDs] = "mx.other.test, MX.Support.Example.com"
	if result := f.process(t, agentEmail(agentAddress(42, "7"), nil)); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("result %+v", result)
	}
}

func TestAgentReplyFromAnUntrustedServerIsRejected(t *testing.T) {
	f := newAgentFixture(t)
	forged := ParseAuthenticationResults("mx.attacker.test; dmarc=pass header.from=example.com")
	result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.Authentication = forged }))
	f.expectRejected(t, result, RejectNotAuthenticated)
}

func TestAgentReplySESVerdictsNeedNoTrustedID(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.AgentRepliesTrustedAuthservIDs = nil
	ses := SenderAuthenticationFromSES(sesVerdicts("PASS", "PASS", "PASS"), "dana@example.com", nil)
	if result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.Authentication = ses })); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("result %+v", result)
	}
}

func TestAgentReplyUnauthenticatedAcceptedWhenNotRequired(t *testing.T) {
	f := newAgentFixture(t)
	no := false
	f.config.Config.AgentRepliesRequireAuthentication = &no
	if result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.Authentication = nil })); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("result %+v", result)
	}
}

func TestAgentReplyTamperedAddressIsRejectedWithoutNotice(t *testing.T) {
	good := agentAddress(42, "7")
	for name, address := range map[string]string{
		"tampered MAC":      strings.Replace(good, good[strings.Index(good, "@")-16:strings.Index(good, "@")], "0123456789abcdef", 1),
		"another user id":   strings.Replace(good, ".a7.", ".a8.", 1),
		"another ticket id": strings.Replace(good, "reply+42.", "reply+43.", 1),
	} {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t)
			f.expectRejected(t, f.process(t, agentEmail(address, nil)), RejectInvalidAddress)
			if len(f.notices.sent) != 0 {
				t.Errorf("notices %v", f.notices.sent)
			}
		})
	}
}

func TestAgentReplyUnknownUserIsRejectedWithoutNotice(t *testing.T) {
	f := newAgentFixture(t)
	f.expectRejected(t, f.process(t, agentEmail(agentAddress(42, "99"), nil)), RejectUnknownUser)
	if len(f.notices.sent) != 0 {
		t.Errorf("notices %v", f.notices.sent)
	}
}

func TestAgentReplyToAMissingTicketIsRejectedAndTheAgentTold(t *testing.T) {
	f := newAgentFixture(t)
	f.expectRejected(t, f.process(t, agentEmail(agentAddress(77, "7"), nil)), RejectTicketNotFound)
	if len(f.notices.sent) != 1 || f.notices.sent[0].TicketID != 77 || f.notices.sent[0].Ticket != nil {
		t.Errorf("notices %+v", f.notices.sent)
	}
}

// Covers losing a department or account, and no longer being staff: the
// directory says no.
func TestAgentReplyFromSomeoneWithoutAccessIsRejected(t *testing.T) {
	f := newAgentFixture(t)
	f.dir.staff["7"] = false
	f.expectRejected(t, f.process(t, agentEmail(agentAddress(42, "7"), nil)), RejectNoAccess)
	if f.notices.to("dana@example.com") != 1 {
		t.Errorf("notices %v", f.notices.sent)
	}
	f.dir.staff["7"] = true
	if result := f.process(t, agentEmail(agentAddress(42, "7"), nil)); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("back in: %+v", result)
	}
}

func TestAgentNoteNeedsNotePermission(t *testing.T) {
	f := newAgentFixture(t)
	f.dir.noNotes = map[models.UserID]bool{"7": true}
	f.expectRejected(t, f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.BodyText = "#note\nChecked." })), RejectNoAccess)
	if result := f.process(t, agentEmail(agentAddress(42, "7"), nil)); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("reply: %+v", result)
	}
}

func TestAgentReplyFromADomainNotAllowed(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.AgentRepliesAllowedDomains = []string{"corp.example.net"}
	f.expectRejected(t, f.process(t, agentEmail(agentAddress(42, "7"), nil)), RejectDomainNotAllowed)
	f.settings[SettingAgentRepliesAllowedDomains] = "example.com, corp.example.net"
	if result := f.process(t, agentEmail(agentAddress(42, "7"), nil)); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("allowed: %+v", result)
	}
}

func TestAgentReplySavesOnlyTheNewText(t *testing.T) {
	for fixture, want := range map[string]string{
		"gmail.txt":       "I've reset the printer queue. Can you try again and let me know?\n\nDana",
		"outlook.txt":     "Hi Sam,\n\nThe replacement ships Monday.\n\nRegards,\nDana Agent",
		"apple-macos.txt": "Will do, I'll send the label today.",
	} {
		f := newAgentFixture(t)
		body := replyFixture(t, fixture)
		f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.BodyText = body }))
		if len(f.writer.replyCalls) != 1 || f.writer.replyCalls[0].body != want {
			t.Errorf("%s: %+v", fixture, f.writer.replyCalls)
		}
	}
}

func TestAgentReplyHTMLOnlySavesTheNewMarkup(t *testing.T) {
	f := newAgentFixture(t)
	body := replyFixture(t, "outlook.html")
	f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.BodyText = ""; m.BodyHTML = body }))
	if len(f.writer.replyCalls) != 1 {
		t.Fatalf("replies %d", len(f.writer.replyCalls))
	}
	got := f.writer.replyCalls[0].body
	if !strings.Contains(got, "<i>Monday</i>") || strings.Contains(got, "From:") || strings.Contains(got, "Reply above this line") {
		t.Errorf("body %q", got)
	}
}

func TestSanitizeReplyHTMLKeepsOnlyFormatting(t *testing.T) {
	got := SanitizeReplyHTML(`<p onclick="x()">Hi <b>there</b><script>alert(1)</script> <a href="javascript:alert(1)">bad</a> <a href="https://example.com" style="c">ok</a><img src="https://example.com/a.png" alt="a" onerror="x()"></p>`)
	want := `<p>Hi <b>there</b> <a>bad</a> <a href="https://example.com">ok</a><img src="https://example.com/a.png" alt="a"></p>`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestAgentReplyWithNothingAboveTheQuoteIsRejected(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) {
		m.BodyText = "On Tue, Dec 9, 2026 at 10:15 AM Acme <x@y.test> wrote:\n> ##- Reply above this line -##\n> old"
	}))
	f.expectRejected(t, result, RejectEmptyBody)
}

func TestAgentNoteBecomesAnInternalNote(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) {
		m.BodyText = "\n#note\nCustomer is on the legacy plan, check billing first.\n\nOn Tue, Dec 9, 2026 at 10:15 AM Acme <x@y.test> wrote:\n> old"
	}))
	if !result.InternalNote || len(f.writer.replyCalls) != 1 {
		t.Fatalf("result %+v", result)
	}
	call := f.writer.replyCalls[0]
	if !call.internal || call.body != "Customer is on the legacy plan, check billing first." || *call.authorID != "7" {
		t.Errorf("reply %+v", call)
	}
}

func TestAgentNoteCommandIsCaseInsensitiveInHTML(t *testing.T) {
	f := newAgentFixture(t)
	f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) {
		m.BodyText = ""
		m.BodyHTML = "<div>#NOTE<br>Checked the <b>logs</b>.</div>"
	}))
	if len(f.writer.replyCalls) != 1 || !f.writer.replyCalls[0].internal || f.writer.replyCalls[0].body != "<div>Checked the <b>logs</b>.</div>" {
		t.Errorf("%+v", f.writer.replyCalls)
	}
}

func TestAgentNoteOnlyAsTheExactFirstLine(t *testing.T) {
	f := newAgentFixture(t)
	f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.BodyText = "See #note below\n#note" }))
	if len(f.writer.replyCalls) != 1 || f.writer.replyCalls[0].internal {
		t.Errorf("%+v", f.writer.replyCalls)
	}
}

func TestAgentOutOfOfficeIsIgnoredWithoutNotice(t *testing.T) {
	f := newAgentFixture(t)
	result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) {
		m.Headers = map[string]string{"Auto-Submitted": "auto-replied"}
		m.BodyText = "I am out of the office until Monday."
		m.Authentication = nil
	}))
	if result.Outcome != OutcomeIgnored || len(f.writer.replyCalls) != 0 || len(f.writer.createCalls) != 0 || len(f.notices.sent) != 0 {
		t.Fatalf("result %+v, notices %v", result, f.notices.sent)
	}
}

func TestAgentRejectionNoticesAreRateLimited(t *testing.T) {
	f := newAgentFixture(t)
	for i := 1; i <= 5; i++ {
		result := f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.FromEmail = fmt.Sprintf("spoof%d@evil.test", i) }))
		if result.Outcome != OutcomeRejected {
			t.Fatalf("attempt %d: %+v", i, result)
		}
	}
	if got := f.notices.to("dana@example.com"); got != RejectionNoticesPerHour {
		t.Errorf("notices %d, want %d", got, RejectionNoticesPerHour)
	}
}

func TestAgentRejectionNoticesCanBeTurnedOff(t *testing.T) {
	f := newAgentFixture(t)
	f.settings[SettingAgentRepliesNotifyOnRejection] = "0"
	f.expectRejected(t, f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.FromEmail = "x@evil.test" })), RejectSenderMismatch)
	if len(f.notices.sent) != 0 {
		t.Errorf("notices %v", f.notices.sent)
	}
}

func TestAgentAddressTakesTodaysPathWhileTheFeatureIsOff(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.AgentRepliesEnabled = false
	result := f.process(t, agentEmail(agentAddress(42, "7"), nil))
	if result.Outcome != OutcomeCreatedNew || len(f.writer.replyCalls) != 0 {
		t.Fatalf("result %+v", result)
	}
}

func TestAgentRepliesSwitchedOnBySetting(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.AgentRepliesEnabled = false
	f.settings[SettingAgentRepliesEnabled] = "1"
	if result := f.process(t, agentEmail(agentAddress(42, "7"), nil)); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("result %+v", result)
	}
}

func TestAgentRepliesWithoutADirectoryFailClosed(t *testing.T) {
	f := newAgentFixture(t)
	f.svc.WithAgentReplies(AgentReplies{})
	f.expectRejected(t, f.process(t, agentEmail(agentAddress(42, "7"), nil)), RejectUnknownUser)
}

// reopen_on_reply for each kind of reply and each value.
func TestReopenOnEmailedReplyFollowsTheSetting(t *testing.T) {
	cases := []struct {
		kind, mode   string
		from, expect int
	}{
		{ReplyKindRequester, ReopenAlways, models.StatusResolved, models.StatusReopened},
		{ReplyKindRequester, ReopenAlways, models.StatusClosed, models.StatusReopened},
		{ReplyKindRequester, ReopenResolvedOnly, models.StatusResolved, models.StatusReopened},
		{ReplyKindRequester, ReopenResolvedOnly, models.StatusClosed, models.StatusClosed},
		{ReplyKindRequester, ReopenNever, models.StatusResolved, models.StatusResolved},
		{ReplyKindRequester, ReopenNever, models.StatusClosed, models.StatusClosed},
		{ReplyKindAgent, ReopenAlways, models.StatusResolved, models.StatusReopened},
		{ReplyKindAgent, ReopenAlways, models.StatusClosed, models.StatusReopened},
		{ReplyKindAgent, ReopenResolvedOnly, models.StatusResolved, models.StatusReopened},
		{ReplyKindAgent, ReopenResolvedOnly, models.StatusClosed, models.StatusClosed},
		{ReplyKindAgent, ReopenNever, models.StatusResolved, models.StatusResolved},
		{ReplyKindAgent, ReopenNever, models.StatusClosed, models.StatusClosed},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s %s %d", c.kind, c.mode, c.from), func(t *testing.T) {
			f := newAgentFixture(t)
			if c.kind == ReplyKindRequester {
				f.config.Config.ReopenOnRequesterReply = c.mode
			} else {
				f.config.Config.ReopenOnAgentReply = c.mode
			}
			if got := f.emailedReply(t, c.kind, c.from); got != c.expect {
				t.Errorf("status %d, want %d", got, c.expect)
			}
		})
	}
}

func TestReopenDefaultsKeepRequesterReopeningAndLeaveAgentRepliesAlone(t *testing.T) {
	f := newAgentFixture(t)
	if got := f.emailedReply(t, ReplyKindRequester, models.StatusClosed); got != models.StatusReopened {
		t.Errorf("requester: %d", got)
	}
	g := newAgentFixture(t)
	if got := g.emailedReply(t, ReplyKindAgent, models.StatusResolved); got != models.StatusResolved {
		t.Errorf("agent: %d", got)
	}
	// A service with no reply settings at all reopens as before.
	h := newAgentFixture(t)
	h.svc.WithReplySettings(nil)
	if got := h.emailedReply(t, ReplyKindRequester, models.StatusResolved); got != models.StatusReopened {
		t.Errorf("no settings: %d", got)
	}
}

func TestReopenSettingOverridesConfig(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.ReopenOnRequesterReply = ReopenAlways
	f.settings[SettingReopenOnRequesterReply] = ReopenNever
	if got := f.emailedReply(t, ReplyKindRequester, models.StatusResolved); got != models.StatusResolved {
		t.Errorf("requester: %d", got)
	}
	g := newAgentFixture(t)
	g.settings[SettingReopenOnAgentReply] = ReopenAlways
	if got := g.emailedReply(t, ReplyKindAgent, models.StatusResolved); got != models.StatusReopened {
		t.Errorf("agent: %d", got)
	}
}

func TestAgentNoteNeverReopens(t *testing.T) {
	f := newAgentFixture(t)
	f.config.Config.ReopenOnAgentReply = ReopenAlways
	f.ticket.Status = models.StatusResolved
	f.process(t, agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.BodyText = "#note\nChecked the logs." }))
	if len(f.writer.statusCalls) != 0 || len(f.writer.replyCalls) != 1 || !f.writer.replyCalls[0].internal {
		t.Errorf("status calls %v, replies %+v", f.writer.statusCalls, f.writer.replyCalls)
	}
}

func TestRequesterQuotedHistoryCutOnlyWhenStripIsOn(t *testing.T) {
	f := newAgentFixture(t)
	body := replyFixture(t, "gmail.txt")
	customer := func(m *InboundMessage) {
		m.FromEmail = "customer@example.com"
		m.BodyText = body
	}
	f.ticket.RequesterID = nil
	guest := "customer@example.com"
	f.ticket.GuestEmail = &guest
	f.process(t, agentEmail(BuildReplyTo(42, agentSecret, agentDomain), customer))
	f.settings[SettingStripQuotedRequesterReplies] = "1"
	f.process(t, agentEmail(BuildReplyTo(42, agentSecret, agentDomain), customer))
	if len(f.writer.replyCalls) != 2 || f.writer.replyCalls[0].body != body ||
		f.writer.replyCalls[1].body != "I've reset the printer queue. Can you try again and let me know?\n\nDana" {
		t.Errorf("%+v", f.writer.replyCalls)
	}
}

// emailedReply sends a requester or agent reply to a ticket in status from
// and returns the status the writer moved it to (from when untouched).
func (f *agentFixture) emailedReply(t *testing.T, kind string, from int) int {
	t.Helper()
	f.ticket.Status = from
	guest := "sam@customer.test"
	f.ticket.GuestEmail = &guest
	var m InboundMessage
	if kind == ReplyKindAgent {
		m = agentEmail(agentAddress(42, "7"), func(m *InboundMessage) { m.BodyText = "One more thing." })
	} else {
		m = agentEmail(BuildReplyTo(42, agentSecret, agentDomain), func(m *InboundMessage) {
			m.FromEmail = "sam@customer.test"
			m.BodyText = "One more thing."
		})
	}
	if result := f.process(t, m); result.Outcome != OutcomeRepliedToExisting {
		t.Fatalf("result %+v", result)
	}
	status := from
	for _, c := range f.writer.statusCalls {
		status = c.newStatus
	}
	return status
}
