package email

import (
	"bytes"
	"errors"
	"io"
	"net/textproto"
	"strings"

	_ "github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
)

// Keep header order for sender authentication. Additional routing headers
// are retained even when a forwarding mailbox already supplied a To address.
func parseIMAP(raw []byte) (InboundMessage, error) {
	r, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return InboundMessage{}, err
	}
	defer func() { _ = r.Close() }()
	from, err := r.Header.AddressList("From")
	if err != nil || len(from) != 1 || from[0].Address == "" {
		return InboundMessage{}, errors.New("expected a single From address")
	}
	h := r.Header
	subject, err := h.Subject()
	if err != nil {
		return InboundMessage{}, err
	}
	m := InboundMessage{FromEmail: from[0].Address, FromName: from[0].Name, Subject: subject, Headers: make(map[string]string),
		MessageID: strings.TrimSpace(h.Get("Message-ID")), InReplyTo: h.Get("In-Reply-To"), References: h.Get("References")}
	if to, err := h.AddressList("To"); err == nil && len(to) > 0 {
		m.ToEmail = to[0].Address
	}
	var ordered []HeaderField
	for it := h.Fields(); it.Next(); {
		key := textproto.CanonicalMIMEHeaderKey(it.Key())
		value := it.Value()
		ordered = append(ordered, HeaderField{Name: key, Value: value})
		if _, exists := m.Headers[key]; !exists {
			m.Headers[key] = value
		} else if key == "To" || key == "Delivered-To" || key == "X-Original-To" {
			m.Headers[key] += ", " + value
		}
	}
	m.Authentication = SenderAuthenticationFromHeaders(ordered)
	remaining := int64(imapMessageLimit)
	for count := 0; ; count++ {
		part, err := r.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return InboundMessage{}, err
		}
		if count >= 100 {
			return InboundMessage{}, errors.New("too many MIME parts")
		}
		body, err := io.ReadAll(io.LimitReader(part.Body, remaining+1))
		if err != nil {
			return InboundMessage{}, err
		}
		remaining -= int64(len(body))
		if remaining < 0 {
			return InboundMessage{}, errors.New("decoded IMAP message too large")
		}
		switch header := part.Header.(type) {
		case *mail.InlineHeader:
			kind, _, err := header.ContentType()
			if err != nil {
				return InboundMessage{}, err
			}
			if kind == "text/html" && m.BodyHTML == "" {
				m.BodyHTML = string(body)
			}
			if (kind == "text/plain" || kind == "") && m.BodyText == "" {
				m.BodyText = string(body)
			}
		case *mail.AttachmentHeader:
			name, err := header.Filename()
			if err != nil {
				return InboundMessage{}, err
			}
			kind, _, err := header.ContentType()
			if err != nil {
				return InboundMessage{}, err
			}
			m.Attachments = append(m.Attachments, InboundAttachment{Name: name, ContentType: kind, SizeBytes: int64(len(body)), Content: body})
		}
	}
	return m, nil
}
