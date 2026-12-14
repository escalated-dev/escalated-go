package email

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

func TestIMAPFetchPreservesUnreadFlagUntilAcknowledged(t *testing.T) {
	fixture := httptest.NewTLSServer(nil)
	defer fixture.Close()
	pool := x509.NewCertPool()
	pool.AddCert(fixture.Certificate())
	listener, err := tls.Listen("tcp", "127.0.0.1:0", fixture.TLS)
	if err != nil {
		t.Fatal(err)
	}
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("test", "fixture")
	backend.AddUser(user)
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	raw := "From: customer@example.test\r\nSubject: Hello\r\n\r\nBody\r\n"
	if _, err := user.Append("INBOX", strings.NewReader(raw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	server := imapserver.New(&imapserver.Options{NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
		return backend.NewSession(), nil, nil
	}})
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", listener.Addr().String(), &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	client := imapclient.New(conn, nil)
	defer func() { _ = client.Close() }()
	if err := client.Login("test", "fixture").Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	box := imapConnection{client}
	ids, err := box.unseen(5)
	if err != nil || len(ids) != 1 {
		t.Fatalf("initial search %v %v", ids, err)
	}
	got, err := box.peek(ids[0], imapMessageLimit)
	if err != nil || string(got) != raw {
		t.Fatalf("peek %q %v", got, err)
	}
	if left, err := box.unseen(5); err != nil || len(left) != 1 {
		t.Fatalf("peek changed flags %v %v", left, err)
	}
	if err := box.markSeen(ids[0]); err != nil {
		t.Fatal(err)
	}
	if left, err := box.unseen(5); err != nil || len(left) != 0 {
		t.Fatalf("seen message still present %v %v", left, err)
	}
}

type testMailbox struct {
	messages map[uint32]string
	seen     []uint32
}

func (b *testMailbox) unseen(limit int) ([]uint32, error) {
	return []uint32{1, 2, 3, 4, 5}[:limit], nil
}
func (b *testMailbox) peek(uid uint32, limit int64) ([]byte, error) {
	return []byte(b.messages[uid]), nil
}
func (b *testMailbox) markSeen(uid uint32) error { b.seen = append(b.seen, uid); return nil }

func TestIMAPMarksOnlyCompletedMessages(t *testing.T) {
	raw := "From: Reader <reader@example.test>\r\nTo: support@example.test\r\nSubject: Test\r\n"
	b := &testMailbox{messages: map[uint32]string{
		1: raw + "Message-ID: <a@example.test>\r\n\r\nHello",
		2: raw + "\r\nFailed",
		3: "Missing sender\r\n\r\nMalformed",
		4: raw + "Delivered-To: reply+1.a2.0000000000000000@example.test\r\n\r\nReserved",
		5: raw + "\r\nBusy",
	}}
	var messages []InboundMessage
	route := func(_ context.Context, m InboundMessage) (ProcessResult, error) {
		messages = append(messages, m)
		switch strings.TrimSpace(m.BodyText) {
		case "Failed":
			return ProcessResult{}, errors.New("temporary")
		case "Busy":
			return ProcessResult{Outcome: OutcomeSkipped, Reason: "in_progress"}, nil
		case "Reserved":
			return ProcessResult{Outcome: OutcomeRejected}, nil
		}
		return ProcessResult{Outcome: OutcomeCreatedNew, TicketID: 1}, nil
	}
	cfg := IMAPConfig{Host: "mail.example.test", Username: "support", Mailbox: "INBOX", BatchSize: 5}
	n, err := pollMailbox(context.Background(), b, cfg, 42, route)
	if err == nil || n != 2 || len(b.seen) != 2 || b.seen[0] != 1 || b.seen[1] != 4 {
		t.Fatalf("completed=%d seen=%v err=%v", n, b.seen, err)
	}
	if len(messages) != 4 || messages[0].MessageID != "<a@example.test>" || messages[0].FromEmail != "reader@example.test" || messages[2].Header("Delivered-To") == "" {
		t.Fatalf("messages=%+v", messages)
	}
	fallback := messages[1].MessageID
	if fallback == "" || fallback != imapIdentity(cfg, 42, 2) || fallback == imapIdentity(cfg, 43, 2) || fallback == imapIdentity(cfg, 42, 3) {
		t.Fatal("unstable mailbox identity")
	}
}

func TestIMAPParsesOrderedHeadersAndMIME(t *testing.T) {
	raw := "From: Agent <agent@example.test>\r\nTo: inbox@example.test\r\nSubject: =?UTF-8?Q?Caf=C3=A9?=\r\nAuthentication-Results: inbound.test; dmarc=fail header.from=example.test\r\nAuthentication-Results: forged.test; dmarc=pass header.from=example.test\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nHello\r\n--m\r\nContent-Disposition: attachment; filename=note.txt\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\naGk=\r\n--m--\r\n"
	m, err := parseIMAP([]byte(raw))
	if err != nil || m.Subject != "Café" || strings.TrimSpace(m.BodyText) != "Hello" || len(m.Attachments) != 1 || string(m.Attachments[0].Content) != "hi" || !strings.HasPrefix(m.Header("Authentication-Results"), "inbound.test;") {
		t.Fatalf("message=%+v err=%v", m, err)
	}
}
