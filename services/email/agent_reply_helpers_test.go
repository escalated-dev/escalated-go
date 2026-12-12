package email

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Ports of escalated-laravel's AgentReplyToTest, QuotedReplyTest and
// SenderAuthenticationTest.

func TestBuildAgentReplyToBindsTicketAndUser(t *testing.T) {
	address, ok := BuildAgentReplyTo(42, "7", "secret", "support.example.com")
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte("42|7|agent"))
	want := "reply+42.a7." + hex.EncodeToString(mac.Sum(nil))[:16] + "@support.example.com"
	if !ok || address != want {
		t.Fatalf("got %q %v, want %q", address, ok, want)
	}
	ticketID, userID, ok := VerifyAgentReplyTo(address, "secret")
	if !ok || ticketID != 42 || userID != "7" {
		t.Fatalf("verify: %d %q %v", ticketID, userID, ok)
	}
	if !IsAgentReplyTo(address) {
		t.Error("IsAgentReplyTo false")
	}
}

func TestAgentReplyToKeepsUUIDAndULIDSpelling(t *testing.T) {
	for _, id := range []string{"9b2f3c1e-2d4a-4b8e-9f00-1a2b3c4d5e6f", "01HZX3M4N5P6Q7R8S9T0VWXYZA"} {
		address, ok := BuildAgentReplyTo(5, id, "secret", "d.test")
		_, got, verified := VerifyAgentReplyTo(address, "secret")
		if !ok || !verified || got != id {
			t.Errorf("%s: %q %q %v", id, address, got, verified)
		}
	}
	if _, ok := BuildAgentReplyTo(5, "a.b@c", "secret", "d.test"); ok {
		t.Error("an id that cannot be written into an address was accepted")
	}
}

func TestVerifyAgentReplyToRejectsTamperedAddresses(t *testing.T) {
	address, _ := BuildAgentReplyTo(42, "7", "secret", "d.test")
	mac := strings.Split(address, "@")[0]
	mac = mac[len(mac)-16:]
	for _, bad := range []struct{ address, secret string }{
		{"reply+42.a8." + mac + "@d.test", "secret"},
		{"reply+43.a7." + mac + "@d.test", "secret"},
		{"reply+42.a7.0000000000000000@d.test", "secret"},
		{address, "other-secret"},
		{address, ""},
		{"reply+42.a7." + mac[:8] + "@d.test", "secret"},
	} {
		if _, _, ok := VerifyAgentReplyTo(bad.address, bad.secret); ok {
			t.Errorf("accepted %q with %q", bad.address, bad.secret)
		}
	}
}

func TestVerifyAgentReplyToAcceptsUpperCasedMAC(t *testing.T) {
	address, _ := BuildAgentReplyTo(42, "7", "secret", "d.test")
	if id, user, ok := VerifyAgentReplyTo(strings.ToUpper(address), "secret"); !ok || id != 42 || user != "7" {
		t.Errorf("%d %q %v", id, user, ok)
	}
}

func TestAgentAndRequesterReplyToStayApart(t *testing.T) {
	requester := BuildReplyTo(42, "secret", "d.test")
	agent, _ := BuildAgentReplyTo(42, "7", "secret", "d.test")
	if IsAgentReplyTo(requester) {
		t.Error("requester address has the agent shape")
	}
	if _, _, ok := VerifyAgentReplyTo(requester, "secret"); ok {
		t.Error("requester address verified as agent")
	}
	if _, ok := VerifyReplyTo(agent, "secret"); ok {
		t.Error("agent address verified as requester")
	}
	if id, ok := VerifyReplyTo(requester, "secret"); !ok || id != 42 {
		t.Error("requester address no longer verifies")
	}
}

func replyFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "email-replies", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestStripQuotedTextKeepsOnlyTheNewText(t *testing.T) {
	for fixture, want := range map[string]string{
		"gmail.txt":                    "I've reset the printer queue. Can you try again and let me know?\n\nDana",
		"apple-ios.txt":                "Thanks, that fixed it.\n\nSent from my iPhone",
		"apple-macos.txt":              "Will do, I'll send the label today.",
		"outlook.txt":                  "Hi Sam,\n\nThe replacement ships Monday.\n\nRegards,\nDana Agent",
		"outlook-original-message.txt": "Approved, go ahead with the refund.",
	} {
		if got := StripQuotedText(replyFixture(t, fixture), true); got != want {
			t.Errorf("%s: got %q, want %q", fixture, got, want)
		}
	}
}

func TestStripQuotedTextCutsAtTheMarker(t *testing.T) {
	if got := StripQuotedText("Sounds good.\n\n##- Reply above this line -##\nOld text", true); got != "Sounds good." {
		t.Errorf("got %q", got)
	}
	if got := StripQuotedText("Ja.\n> ##- Oberhalb dieser Zeile antworten -##\n> Alt", true); got != "Ja." {
		t.Errorf("got %q", got)
	}
}

func TestStripQuotedTextLeavesUnquotedBodies(t *testing.T) {
	body := "Line one\n\nOn second thought, keep it open.\nThanks"
	if got := StripQuotedText(body, true); got != body {
		t.Errorf("got %q", got)
	}
}

func TestStripQuotedTextKeepsWholeWhenNothingIsAbove(t *testing.T) {
	body := "On Tue, Dec 9, 2026 at 10:15 AM Acme <a@b.c> wrote:\n> old\n\nMy answer below the quote."
	if got := StripQuotedText(body, true); got != body {
		t.Errorf("keep whole: %q", got)
	}
	if got := StripQuotedText(body, false); got != "" {
		t.Errorf("not keep whole: %q", got)
	}
}

func TestStripQuotedHTMLKeepsTheFormattingAboveTheCut(t *testing.T) {
	for _, c := range []struct {
		fixture       string
		kept, removed []string
	}{
		{"gmail.html", []string{"<b>Can you try again</b>", "Dana"}, []string{"gmail_quote", "wrote:", "Reply above this line", "still smoking"}},
		{"outlook.html", []string{"<i>Monday</i>", "Dana"}, []string{"From:", "divRplyFwdMsg", "Reply above this line", "ESC-00042"}},
		{"apple.html", []string{"<u>fixed</u>", "Sent from my iPhone"}, []string{"wrote:", "blockquote", "Reply above this line"}},
	} {
		got := StripQuotedHTML(replyFixture(t, c.fixture), true)
		for _, k := range c.kept {
			if !strings.Contains(got, k) {
				t.Errorf("%s: %q missing from %q", c.fixture, k, got)
			}
		}
		for _, r := range c.removed {
			if strings.Contains(got, r) {
				t.Errorf("%s: %q left in %q", c.fixture, r, got)
			}
		}
	}
}

const googleResults = "mx.google.com; dkim=pass header.i=@example.com header.s=s1 header.b=abc; " +
	"spf=pass (google.com: domain of dana@example.com designates 192.0.2.1 as permitted sender) smtp.mailfrom=dana@example.com; " +
	"dmarc=pass (p=REJECT sp=REJECT dis=NONE) header.from=example.com"

func TestParseAuthenticationResults(t *testing.T) {
	got := ParseAuthenticationResults(googleResults)
	want := &SenderAuthentication{
		Source: AuthSourceHeader, AuthservID: "mx.google.com",
		SPF: "pass", SPFDomain: "example.com",
		DKIM: "pass", DKIMDomains: []string{"example.com"},
		DMARC: "pass", DMARCDomain: "example.com",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestDMARCPassForTheFromDomain(t *testing.T) {
	a := ParseAuthenticationResults(googleResults)
	trusted := []string{"mx.google.com"}
	if EvaluateSenderAuthentication(a, "example.com", trusted) != AuthPass {
		t.Error("example.com did not pass")
	}
	if EvaluateSenderAuthentication(a, "other.test", trusted) == AuthPass {
		t.Error("other.test passed")
	}
}

func TestSPFAndDKIMMustBothPassAligned(t *testing.T) {
	for name, c := range map[string]struct {
		header string
		passes bool
	}{
		"both aligned":                 {"mx.test; spf=pass smtp.mailfrom=bounce.example.com; dkim=pass header.d=example.com; dmarc=none", true},
		"dkim for another domain":      {"mx.test; spf=pass smtp.mailfrom=example.com; dkim=pass header.d=esp.test; dmarc=none", false},
		"spf for another domain":       {"mx.test; spf=pass smtp.mailfrom=esp.test; dkim=pass header.d=example.com", false},
		"spf softfail":                 {"mx.test; spf=softfail smtp.mailfrom=example.com; dkim=pass header.d=example.com", false},
		"no dkim":                      {"mx.test; spf=pass smtp.mailfrom=example.com", false},
		"dmarc fail":                   {"mx.test; spf=fail smtp.mailfrom=example.com; dkim=fail header.d=example.com; dmarc=fail header.from=example.com", false},
		"one of two signatures passes": {"mx.test; dkim=fail header.d=esp.test; dkim=pass header.d=example.com; spf=pass smtp.mailfrom=example.com", true},
		"look-alike domain":            {"mx.test; spf=pass smtp.mailfrom=notexample.com; dkim=pass header.d=notexample.com", false},
	} {
		got := EvaluateSenderAuthentication(ParseAuthenticationResults(c.header), "example.com", []string{"mx.test"}) == AuthPass
		if got != c.passes {
			t.Errorf("%s: passes %v, want %v", name, got, c.passes)
		}
	}
}

func TestSenderAuthenticationFailsClosedWithoutResults(t *testing.T) {
	if got := EvaluateSenderAuthentication(nil, "example.com", []string{"mx.google.com"}); got != AuthFail {
		t.Errorf("trusted list, no results: %s", got)
	}
	if got := EvaluateSenderAuthentication(nil, "example.com", nil); got != AuthNotConfigured {
		t.Errorf("no list, no results: %s", got)
	}
	if ParseAuthenticationResults("") != nil {
		t.Error("empty header parsed")
	}
}

// The three trusted-id cases: no list, a list without the header's
// authserv-id, and a list with it.
func TestHeaderResultsTrustedOnlyFromAConfiguredAuthservID(t *testing.T) {
	a := ParseAuthenticationResults(googleResults)
	if got := EvaluateSenderAuthentication(a, "example.com", nil); got != AuthNotConfigured {
		t.Errorf("no list: %s", got)
	}
	if got := EvaluateSenderAuthentication(a, "example.com", []string{"mx.example.net"}); got != AuthFail {
		t.Errorf("other server: %s", got)
	}
	if got := EvaluateSenderAuthentication(a, "example.com", []string{"mx.example.net", "mx.google.com"}); got != AuthPass {
		t.Errorf("listed: %s", got)
	}
}

func sesVerdicts(spf, dkim, dmarc string) map[string]interface{} {
	r := map[string]interface{}{}
	for key, status := range map[string]string{"spfVerdict": spf, "dkimVerdict": dkim, "dmarcVerdict": dmarc} {
		if status != "" {
			r[key] = map[string]interface{}{"status": status}
		}
	}
	return r
}

func TestSESVerdictsNeedNoTrustedAuthservID(t *testing.T) {
	pass := SenderAuthenticationFromSES(sesVerdicts("", "", "PASS"), "dana@example.com", nil)
	fail := SenderAuthenticationFromSES(sesVerdicts("", "", "FAIL"), "dana@example.com", nil)
	if EvaluateSenderAuthentication(pass, "example.com", nil) != AuthPass {
		t.Error("SES pass did not pass")
	}
	if EvaluateSenderAuthentication(fail, "example.com", nil) != AuthFail {
		t.Error("SES fail did not fail")
	}
	if SenderAuthenticationFromSES(sesVerdicts("", "", ""), "dana@example.com", nil) != nil {
		t.Error("a receipt with no verdicts gave results")
	}
}

func TestSESReceiptVerdicts(t *testing.T) {
	a := SenderAuthenticationFromSES(sesVerdicts("PASS", "PASS", "FAIL"), "bounce@example.com", []string{"v=1; a=rsa-sha256; d=example.com; s=s1; b=abc"})
	if a.Source != AuthSourceSES || a.SPF != "pass" || a.DKIM != "pass" || a.DMARC != "fail" || a.SPFDomain != "example.com" || !reflect.DeepEqual(a.DKIMDomains, []string{"example.com"}) {
		t.Errorf("got %+v", a)
	}
	if EvaluateSenderAuthentication(a, "example.com", nil) != AuthPass {
		t.Error("aligned SPF and DKIM did not pass")
	}
	several := SenderAuthenticationFromSES(sesVerdicts("PASS", "PASS", "GRAY"), "bounce@example.com", []string{"v=1; d=example.com; b=a", "v=1; d=esp.test; b=b"})
	if len(several.DKIMDomains) != 0 || EvaluateSenderAuthentication(several, "example.com", nil) == AuthPass {
		t.Errorf("guessed the DKIM domain: %+v", several)
	}
}

func TestParsersTrustOnlyTheFirstAuthenticationResults(t *testing.T) {
	forged := "attacker.test; dmarc=pass header.from=example.com"
	real := "mx.receiver.test; dmarc=fail header.from=example.com"

	postmark, err := PostmarkInboundParser{}.Parse(map[string]interface{}{
		"FromFull": map[string]interface{}{"Email": "dana@example.com"}, "OriginalRecipient": "support@d.test", "Subject": "x", "TextBody": "x",
		"Headers": []interface{}{
			map[string]interface{}{"Name": "Authentication-Results", "Value": real},
			map[string]interface{}{"Name": "Authentication-Results", "Value": forged},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mailgun, err := MailgunInboundParser{}.Parse(map[string]string{
		"sender": "dana@example.com", "recipient": "support@d.test", "subject": "x", "body-plain": "x",
		"message-headers": `[["Authentication-Results", "` + real + `"], ["Authentication-Results", "` + forged + `"]]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]InboundMessage{"postmark": postmark, "mailgun": mailgun} {
		if m.Authentication == nil || m.Authentication.DMARC != "fail" || m.Authentication.AuthservID != "mx.receiver.test" {
			t.Errorf("%s: %+v", name, m.Authentication)
		}
	}
}

func TestSESParserReadsVerdictsAndIgnoresHeadersInTheMessage(t *testing.T) {
	message := `{"mail":{"source":"dana@example.com","destination":["support@d.test"],` +
		`"headers":[{"name":"Authentication-Results","value":"attacker.test; dmarc=pass header.from=example.com"}],` +
		`"commonHeaders":{"from":["dana@example.com"],"to":["support@d.test"],"subject":"x"}},` +
		`"receipt":{"spfVerdict":{"status":"PASS"},"dkimVerdict":{"status":"FAIL"},"dmarcVerdict":{"status":"FAIL"}}}`
	m, err := SESInboundParser{}.Parse(map[string]interface{}{"Type": "Notification", "Message": message})
	if err != nil {
		t.Fatal(err)
	}
	a := m.Authentication
	if a == nil || a.Source != AuthSourceSES || a.DMARC != "fail" || a.DKIM != "fail" || a.SPF != "pass" {
		t.Errorf("got %+v", a)
	}
}

// An SES notification with no receipt verdicts is
// authentication_not_configured, whether or not trusted mail servers are
// listed (the list is for Authentication-Results headers, not for SES).
func TestSESNotificationWithoutVerdictsIsNotConfigured(t *testing.T) {
	message := `{"mail":{"source":"dana@example.com","destination":["support@d.test"],` +
		`"headers":[{"name":"Authentication-Results","value":"mx.receiver.test; dmarc=pass header.from=example.com"}],` +
		`"commonHeaders":{"from":["dana@example.com"],"to":["support@d.test"],"subject":"x"}},"receipt":{}}`
	m, err := SESInboundParser{}.Parse(map[string]interface{}{"Type": "Notification", "Message": message})
	if err != nil {
		t.Fatal(err)
	}
	for _, trusted := range [][]string{nil, {"mx.receiver.test"}} {
		if got := EvaluateSenderAuthentication(m.Authentication, "example.com", trusted); got != AuthNotConfigured {
			t.Errorf("trusted %v: got %q, want %q", trusted, got, AuthNotConfigured)
		}
	}
}

func TestRecipientAddressesReadsToDeliveredToAndXOriginalTo(t *testing.T) {
	m := InboundMessage{
		ToEmail: "support@d.test",
		Headers: map[string]string{
			"to":            "Dana <Reply+1.A7.ABC@d.test>, support@d.test",
			"Delivered-To":  "reply+1.a7.abc@d.test",
			"X-Original-To": "other@d.test",
		},
	}
	got := m.RecipientAddresses()
	want := []string{"support@d.test", "Reply+1.A7.ABC@d.test", "other@d.test"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
}

func TestReplySettingsFallBackToConfigAndDefaults(t *testing.T) {
	ctx := t.Context()
	var none *ReplySettings
	if none.AgentRepliesEnabled(ctx) || !none.AgentRepliesRequireAuthentication(ctx) || !none.AgentRepliesNotifyOnRejection(ctx) ||
		none.ReopenOnReply(ctx, ReplyKindRequester) != ReopenAlways || none.ReopenOnReply(ctx, ReplyKindAgent) != ReopenNever ||
		none.StripQuotedRequesterReplies(ctx) || none.ReplyMarkerEnabled(ctx) {
		t.Error("nil settings are not the defaults")
	}
	store := mapSettings{}
	no := false
	s := &ReplySettings{Store: store, Config: ReplyConfig{
		AgentRepliesEnabled:               true,
		AgentRepliesRequireAuthentication: &no,
		AgentRepliesAllowedDomains:        []string{"Example.com", "@corp.example.net."},
		ReopenOnRequesterReply:            "sometimes",
		ReopenOnAgentReply:                ReopenResolvedOnly,
	}}
	if !s.AgentRepliesEnabled(ctx) || s.AgentRepliesRequireAuthentication(ctx) ||
		!reflect.DeepEqual(s.AgentRepliesAllowedDomains(ctx), []string{"example.com", "corp.example.net"}) ||
		s.ReopenOnReply(ctx, ReplyKindRequester) != ReopenAlways || s.ReopenOnReply(ctx, ReplyKindAgent) != ReopenResolvedOnly {
		t.Error("config not used")
	}
	store[SettingAgentRepliesEnabled] = "0"
	store[SettingAgentRepliesRequireAuthentication] = "1"
	store[SettingAgentRepliesAllowedDomains] = "only.example.org"
	store[SettingReopenOnAgentReply] = ReopenAlways
	store[SettingReopenOnRequesterReply] = "bogus"
	if s.AgentRepliesEnabled(ctx) || !s.AgentRepliesRequireAuthentication(ctx) ||
		!reflect.DeepEqual(s.AgentRepliesAllowedDomains(ctx), []string{"only.example.org"}) ||
		s.ReopenOnReply(ctx, ReplyKindAgent) != ReopenAlways || s.ReopenOnReply(ctx, ReplyKindRequester) != ReopenAlways {
		t.Error("stored settings did not win")
	}
}
