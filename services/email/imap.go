package email

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const imapMessageLimit = 10 << 20

// IMAPConfig is passed by a host scheduler. Port defaults to 993, Mailbox to
// INBOX and BatchSize to 25. Use a dedicated mailbox with one scheduled reader.
type IMAPConfig struct {
	Host                        string
	Port                        uint16
	Username, Password, Mailbox string
	BatchSize                   int
	// StoreAttachments must tolerate retries, e.g. if marking seen failed.
	// The host controls file types, safe filenames and private storage.
	StoreAttachments func(context.Context, InboundMessage, ProcessResult) error
}

// PollIMAP runs one bounded batch over verified TLS. Only completed messages
// are marked seen. Per-message failures do not block later messages in the batch.
func (s *InboundEmailService) PollIMAP(ctx context.Context, cfg IMAPConfig) (int, error) {
	if s.receipts == nil {
		return 0, errors.New("IMAP requires durable inbound receipts")
	}
	if strings.TrimSpace(cfg.Host) == "" || cfg.Username == "" || cfg.Password == "" {
		return 0, errors.New("IMAP host, username and password are required")
	}
	if cfg.BatchSize == 0 {
		cfg.BatchSize = 25
	}
	if cfg.BatchSize < 1 || cfg.BatchSize > 100 {
		return 0, errors.New("IMAP batch size must be between 1 and 100")
	}
	if cfg.Port == 0 {
		cfg.Port = 993
	}
	if cfg.Mailbox == "" {
		cfg.Mailbox = "INBOX"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 15 * time.Second}, Config: &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))))
	if err != nil {
		return 0, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	c := imapclient.New(conn, nil)
	defer func() { _ = c.Close() }()
	if err := c.Login(cfg.Username, cfg.Password).Wait(); err != nil {
		return 0, fmt.Errorf("IMAP login: %w", err)
	}
	box, err := c.Select(cfg.Mailbox, nil).Wait()
	if err != nil {
		return 0, err
	}
	if box.UIDValidity == 0 {
		return 0, errors.New("mailbox did not provide UIDVALIDITY")
	}
	return pollMailbox(ctx, imapConnection{c}, cfg, box.UIDValidity, s.Process)
}

type mailbox interface {
	unseen(int) ([]uint32, error)
	peek(uint32, int64) ([]byte, error)
	markSeen(uint32) error
}
type imapConnection struct{ *imapclient.Client }

func (c imapConnection) unseen(limit int) ([]uint32, error) {
	data, err := c.UIDSearch(&imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}, Smaller: imapMessageLimit + 1}, nil).Wait()
	if err != nil {
		return nil, err
	}
	uids := make([]uint32, 0, limit)
	for _, uid := range data.AllUIDs() {
		uids = append(uids, uint32(uid))
		if len(uids) == limit {
			break
		}
	}
	return uids, nil
}

func (c imapConnection) peek(uid uint32, limit int64) ([]byte, error) {
	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: limit + 1}}
	messages, err := c.Fetch(imap.UIDSetNum(imap.UID(uid)), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, err
	}
	for _, msg := range messages {
		if msg.UID == imap.UID(uid) && len(msg.BodySection) == 1 {
			return msg.BodySection[0].Bytes, nil
		}
	}
	return nil, errors.New("message disappeared before fetch")
}

func (c imapConnection) markSeen(uid uint32) error {
	return c.Store(imap.UIDSetNum(imap.UID(uid)), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagSeen}}, nil).Close()
}

func imapIdentity(cfg IMAPConfig, validity, uid uint32) string {
	material := fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%d\x00%d", strings.ToLower(cfg.Host), cfg.Port, cfg.Username, cfg.Mailbox, validity, uid)
	return fmt.Sprintf("<imap-%x@escalated.local>", sha256.Sum256([]byte(material)))
}

type inboundProcessor func(context.Context, InboundMessage) (ProcessResult, error)

func pollMailbox(ctx context.Context, b mailbox, cfg IMAPConfig, validity uint32, process inboundProcessor) (int, error) {
	ids, err := b.unseen(cfg.BatchSize)
	if err != nil {
		return 0, err
	}
	completed := 0
	var failures []error
	for _, uid := range ids {
		if ctx.Err() != nil {
			return completed, errors.Join(ctx.Err(), errors.Join(failures...))
		}
		if err := deliverUID(ctx, b, cfg, validity, uid, process); err != nil {
			failures = append(failures, fmt.Errorf("UID %d: %w", uid, err))
			continue
		}
		completed++
	}
	return completed, errors.Join(failures...)
}

func deliverUID(ctx context.Context, b mailbox, cfg IMAPConfig, validity, uid uint32, process inboundProcessor) error {
	raw, err := b.peek(uid, imapMessageLimit)
	if err != nil {
		return err
	}
	if len(raw) > imapMessageLimit {
		return errors.New("IMAP message too large")
	}
	m, err := parseIMAP(raw)
	if err != nil {
		return err
	}
	if m.MessageID == "" {
		m.MessageID = imapIdentity(cfg, validity, uid)
	}
	result, err := process(ctx, m)
	if err != nil {
		return err
	}
	if result.Reason == "in_progress" {
		return errors.New("delivery still in progress")
	}
	if len(m.Attachments) > 0 && (result.Outcome == OutcomeCreatedNew || result.Outcome == OutcomeRepliedToExisting) {
		if cfg.StoreAttachments == nil {
			return errors.New("IMAP attachment storage is not configured")
		}
		if err := cfg.StoreAttachments(ctx, m, result); err != nil {
			return err
		}
	}
	return b.markSeen(uid)
}
