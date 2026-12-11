package email

import (
	"context"
	"regexp"
	"strings"

	"github.com/escalated-dev/escalated-go/models"
)

// InboundMessage is the transport-agnostic representation of an
// inbound email, independent of the source adapter (Postmark,
// Mailgun, SES, IMAP, etc.).
//
// Adapters normalize their provider-specific webhook payload into
// this shape; InboundRouter.ResolveTicket then maps it to an
// existing ticket via canonical Message-ID parsing + signed
// Reply-To verification.
type InboundMessage struct {
	FromEmail   string
	FromName    string
	ToEmail     string
	Subject     string
	BodyText    string
	BodyHTML    string
	MessageID   string
	InReplyTo   string
	References  string
	Headers     map[string]string
	Attachments []InboundAttachment
	// Authentication holds the sender-authentication results the receiving
	// side reported (SES receipt verdicts, or the first
	// Authentication-Results header), or nil when the parser has none. See
	// SenderAuthentication.
	Authentication *SenderAuthentication
}

var addressPattern = regexp.MustCompile(`[^\s<>,;:"'()]+@[^\s<>,;:"'()]+`)

// Header returns a header value, matching the name without regard to case.
func (m InboundMessage) Header(name string) string {
	if v, ok := m.Headers[name]; ok {
		return v
	}
	for k, v := range m.Headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// RecipientAddresses returns every address this message was delivered to,
// as far as can be told: the parser's recipient, then the To, Delivered-To
// and X-Original-To headers, in that order, without duplicates (compared
// ignoring case; the first spelling is kept, since a user id in an agent
// Reply-To may be case-sensitive).
func (m InboundMessage) RecipientAddresses() []string {
	values := []string{m.ToEmail, m.Header("To"), m.Header("Delivered-To"), m.Header("X-Original-To")}
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		for _, address := range addressPattern.FindAllString(value, -1) {
			key := strings.ToLower(address)
			if !seen[key] {
				seen[key] = true
				out = append(out, address)
			}
		}
	}
	return out
}

// FromDomain returns the domain of the From address, lower-cased.
func (m InboundMessage) FromDomain() string {
	at := strings.LastIndexByte(m.FromEmail, '@')
	if at < 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(m.FromEmail[at+1:]))
}

// IsAutoReply reports whether the message is an automatic reply (an
// out-of-office, a vacation responder): Auto-Submitted other than "no",
// Precedence bulk, junk or auto_reply, or an X-Autoreply or X-Autorespond
// header.
func (m InboundMessage) IsAutoReply() bool {
	autoSubmitted := strings.ToLower(strings.TrimSpace(m.Header("Auto-Submitted")))
	if i := strings.IndexByte(autoSubmitted, ';'); i >= 0 {
		autoSubmitted = strings.TrimSpace(autoSubmitted[:i])
	}
	if autoSubmitted != "" && autoSubmitted != "no" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(m.Header("Precedence"))) {
	case "bulk", "junk", "auto_reply":
		return true
	}
	return strings.TrimSpace(m.Header("X-Autoreply")) != "" || strings.TrimSpace(m.Header("X-Autorespond")) != ""
}

// Body returns the best available body content — plain text
// preferred, HTML fallback, empty string otherwise.
func (m InboundMessage) Body() string {
	if m.BodyText != "" {
		return m.BodyText
	}
	return m.BodyHTML
}

// InboundAttachment represents a single attachment on an inbound
// email. Content is either inlined (small attachments) or served
// from a provider URL.
type InboundAttachment struct {
	Name        string
	ContentType string
	SizeBytes   int64
	Content     []byte
	DownloadURL string
}

// InboundEmailParser is the pluggable interface host apps (or the
// package's default adapters) implement to normalize a provider's
// webhook payload into an InboundMessage.
//
// Name() must match the adapter label on the inbound webhook
// request (`?adapter=...` query or `X-Escalated-Adapter` header).
type InboundEmailParser interface {
	Name() string
	Parse(rawPayload interface{}) (InboundMessage, error)
}

// TicketLookup is the minimal store contract the router needs to
// resolve tickets. Host apps with additional state can embed their
// own store; the router only touches these two methods.
type TicketLookup interface {
	GetTicket(ctx context.Context, id int64) (*models.Ticket, error)
	GetTicketByReference(ctx context.Context, ref string) (*models.Ticket, error)
}

// InboundRouter resolves an inbound email to an existing ticket via
// canonical Message-ID parsing + signed Reply-To verification.
//
// # Resolution order (first match wins)
//
//  1. In-Reply-To parsed via ParseTicketIDFromMessageID — cold-start
//     path, no DB lookup on the header value required.
//  2. References parsed via ParseTicketIDFromMessageID, each id in
//     order.
//  3. Signed Reply-To on ToEmail (reply+{id}.{hmac8}@...) verified
//     with VerifyReplyTo. Survives clients that strip threading
//     headers; forged signatures are rejected via hmac.Equal.
//  4. Subject-line reference tag ([{PREFIX}-...]).
//
// Message-IDs and references are guessable, so once a secret is
// configured (and outbound mail therefore carries the signed
// Reply-To) only path 3 is used. Without a secret the unsigned paths
// remain as a compatibility mode. Either way a match is only a
// lookup: InboundEmailService still requires the sender to be the
// ticket's requester before posting a reply.
//
// Mirrors the NestJS reference and the 5 per-framework inbound-verify
// PRs (Laravel, Rails, Django, Adonis, WordPress) + the greenfield
// .NET / Spring routers.
type InboundRouter struct {
	store        TicketLookup
	domain       string
	secret       string
	subjectRegex *regexp.Regexp
}

// NewInboundRouter constructs a router.
//
// domain is the outbound email domain the package stamps on
// Message-IDs. secret is the HMAC key used for signed Reply-To
// addresses. When set, it is the only path that links mail to a
// ticket; empty falls back to the unsigned header and subject paths.
func NewInboundRouter(store TicketLookup, domain, secret string) *InboundRouter {
	return &InboundRouter{
		store:        store,
		domain:       domain,
		secret:       secret,
		subjectRegex: regexp.MustCompile(`\[([A-Z]+-[0-9A-Z-]+)\]`),
	}
}

// ResolveTicket returns the ticket matching the inbound email, or
// nil on no match (caller should create a new ticket). Errors from
// the store are returned as-is so the caller can decide whether to
// drop, retry, or dead-letter the message.
func (r *InboundRouter) ResolveTicket(ctx context.Context, message InboundMessage) (*models.Ticket, error) {
	// 3. With a secret configured, only the signed Reply-To on the
	// recipient address identifies a ticket.
	if r.secret != "" {
		if message.ToEmail == "" {
			return nil, nil
		}
		ticketID, ok := VerifyReplyTo(message.ToEmail, r.secret)
		if !ok {
			return nil, nil
		}
		return r.store.GetTicket(ctx, ticketID)
	}

	// 1 + 2. Parse canonical Message-IDs out of our own headers.
	for _, raw := range CandidateHeaderMessageIDs(message) {
		ticketID, ok := ParseTicketIDFromMessageID(raw)
		if !ok {
			continue
		}
		ticket, err := r.store.GetTicket(ctx, ticketID)
		if err != nil {
			return nil, err
		}
		if ticket != nil {
			return ticket, nil
		}
	}

	// 3. The signed Reply-To path is handled above.

	// 4. Subject-line reference tag.
	if match := r.subjectRegex.FindStringSubmatch(message.Subject); match != nil {
		ticket, err := r.store.GetTicketByReference(ctx, match[1])
		if err != nil {
			return nil, err
		}
		if ticket != nil {
			return ticket, nil
		}
	}

	return nil, nil
}

// CandidateHeaderMessageIDs returns every candidate Message-ID from
// the inbound headers in the order the mail client sent them.
// Exported for reuse + easy unit testing.
func CandidateHeaderMessageIDs(message InboundMessage) []string {
	ids := make([]string, 0, 4)
	if message.InReplyTo != "" {
		ids = append(ids, strings.TrimSpace(message.InReplyTo))
	}
	if message.References != "" {
		for _, raw := range strings.Fields(message.References) {
			if raw != "" {
				ids = append(ids, raw)
			}
		}
	}
	return ids
}
