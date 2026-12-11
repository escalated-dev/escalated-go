package email

import (
	"context"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/escalated-dev/escalated-go/models"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Why an agent's emailed reply was refused (ProcessResult.Reason). The
// first two never send a notice: the address was forged or names nobody,
// so there is no one trustworthy to tell.
const (
	RejectInvalidAddress              = "invalid_address"
	RejectUnknownUser                 = "unknown_user"
	RejectTicketNotFound              = "ticket_not_found"
	RejectSenderMismatch              = "sender_mismatch"
	RejectNoAccess                    = "no_access"
	RejectDomainNotAllowed            = "domain_not_allowed"
	RejectNotAuthenticated            = "not_authenticated"
	RejectAuthenticationNotConfigured = "authentication_not_configured"
	RejectEmptyBody                   = "empty_body"
)

// NoteCommand, alone on the first non-empty line of an agent's emailed
// reply (any case), makes the reply an internal note.
const NoteCommand = "#note"

// RejectionNoticesPerHour is how many rejection notices one staff member
// can receive per hour.
const RejectionNoticesPerHour = 3

// AgentReplyHint is the line staff copies of notifications carry while
// their Reply-To is their own agent address.
const AgentReplyHint = "Reply to this email to answer the customer, or start with #note for an internal note."

// AgentDirectory is what agent replies by email need to know about the
// host's users. Escalated.InboundEmailService wires one from Config.
type AgentDirectory interface {
	// UserEmail returns the email address stored on the user's account, or
	// "" (with a nil error) when there is no such user.
	UserEmail(ctx context.Context, id models.UserID) (string, error)
	// CanReply reports whether the user is staff (an agent or an admin) and
	// may reply on the ticket (add an internal note, when internal is
	// set): ticket visibility, department and account scoping, and roles
	// and permissions where those are on.
	CanReply(ctx context.Context, id models.UserID, ticket *models.Ticket, internal bool) (bool, error)
}

// AgentReplyRejection is a rejected agent reply, for the notice to the
// agent.
type AgentReplyRejection struct {
	// To is the address stored on the agent's account, never the From
	// address of the rejected message.
	To     string
	UserID models.UserID
	// Ticket is nil when the ticket no longer exists; TicketID is the id
	// the address named either way.
	Ticket   *models.Ticket
	TicketID int64
	// Reason is one of the Reject* codes that send a notice.
	Reason string
}

// AgentReplyNotifier sends the "your reply did not post" notice. The notice
// must go to n.To, be marked Auto-Submitted: auto-generated and carry no
// signed Reply-To, so answering it cannot post anything.
type AgentReplyNotifier interface {
	AgentReplyRejected(ctx context.Context, n AgentReplyRejection) error
}

// RateLimitStore counts hits against a key in a fixed window and returns
// the count in the current window (this hit included). The middleware
// package's guest rate limit stores satisfy it.
type RateLimitStore interface {
	Hit(ctx context.Context, key string, window time.Duration) (count int, resetIn time.Duration, err error)
}

// MemoryRateLimitStore is an in-process RateLimitStore.
type MemoryRateLimitStore struct {
	mu      sync.Mutex
	windows map[string]memoryWindow
	now     func() time.Time
}

type memoryWindow struct {
	count int
	reset time.Time
}

// Hit counts one hit against key.
func (s *MemoryRateLimitStore) Hit(_ context.Context, key string, window time.Duration) (int, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if s.windows == nil {
		s.windows = map[string]memoryWindow{}
	}
	w := s.windows[key]
	if !now.Before(w.reset) {
		w = memoryWindow{reset: now.Add(window)}
		for k, old := range s.windows {
			if !now.Before(old.reset) {
				delete(s.windows, k)
			}
		}
	}
	w.count++
	s.windows[key] = w
	return w.count, w.reset.Sub(now), nil
}

// AgentReplies wires agent replies by email into InboundEmailService.
type AgentReplies struct {
	// Directory looks users up. Nil rejects every agent reply as
	// unknown_user (and logs why).
	Directory AgentDirectory
	// Notifier sends rejection notices. Nil sends none.
	Notifier AgentReplyNotifier
	// Limiter caps the notices per person. Nil uses an in-process store.
	Limiter RateLimitStore
	Logger  *log.Logger
}

// WithReplySettings sets the reply-by-email options: agent replies, reopen
// modes and quoted-history stripping. Without it the service behaves as
// before them (requester replies reopen a resolved or closed ticket, no
// agent replies). Returns the service for chaining.
func (s *InboundEmailService) WithReplySettings(settings *ReplySettings) *InboundEmailService {
	s.settings = settings
	return s
}

// WithAgentReplies enables the agent reply path, which still only runs
// while the agent replies setting is on and the router has an inbound
// secret. Returns the service for chaining.
func (s *InboundEmailService) WithAgentReplies(a AgentReplies) *InboundEmailService {
	if a.Limiter == nil {
		a.Limiter = &MemoryRateLimitStore{}
	}
	s.agents = &a
	return s
}

func (s *InboundEmailService) logf(format string, args ...any) {
	if s.agents != nil && s.agents.Logger != nil {
		s.agents.Logger.Printf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// agentReplyAddress is the agent Reply-To this message was sent to, if
// any. Only looked for while agent replies are on and an inbound secret is
// set; otherwise such a message takes the path it took before. The shape is
// enough to claim the message: whether the MAC is valid is decided in
// processAgentReply, so a forged address is rejected rather than opening a
// ticket.
func (s *InboundEmailService) agentReplyAddress(ctx context.Context, message InboundMessage) string {
	if s.router == nil || s.router.secret == "" || !s.settings.AgentRepliesEnabled(ctx) {
		return ""
	}
	for _, address := range message.RecipientAddresses() {
		if IsAgentReplyTo(address) {
			return address
		}
	}
	return ""
}

// processAgentReply posts a staff member's emailed reply on the ticket, or
// rejects it.
//
// Identity comes from the signed address alone. Each of these must hold,
// in this order, or the message is rejected with the reason shown:
//
//  1. the address MAC verifies                   invalid_address (no notice)
//  2. the user it names exists                   unknown_user (no notice)
//  3. the ticket it names exists                 ticket_not_found
//  4. From equals the user's stored email        sender_mismatch
//  5. the user is staff and may reply on the
//     ticket (visibility, scoping, permissions)  no_access
//  6. From's domain is allowed, when a list is
//     set (agent_replies_allowed_domains)        domain_not_allowed
//  7. sender authentication passes, when
//     agent_replies_require_authentication is
//     on                                         not_authenticated, or
//     (header results with no trusted
//     authserv-id configured)                    authentication_not_configured
//  8. text is left after cutting quoted history  empty_body
//
// A first line of exactly "#note" makes it an internal note. An automatic
// reply (out of office) is ignored before any of this, with no notice.
func (s *InboundEmailService) processAgentReply(ctx context.Context, message InboundMessage, address string) (ProcessResult, error) {
	if message.IsAutoReply() {
		s.logf("[InboundEmailService] automatic reply to an agent address ignored")
		return ProcessResult{Outcome: OutcomeIgnored}, nil
	}

	ticketID, userValue, ok := VerifyAgentReplyTo(address, s.router.secret)
	if !ok {
		return s.rejectAgentReply(ctx, RejectInvalidAddress, "", "", nil, 0), nil
	}
	userID := models.UserID(userValue)

	if s.agents == nil || s.agents.Directory == nil {
		s.logf("[InboundEmailService] agent replies are on but no AgentDirectory is set (WithAgentReplies); rejecting")
		return s.rejectAgentReply(ctx, RejectUnknownUser, userID, "", nil, ticketID), nil
	}
	storedEmail, err := s.agents.Directory.UserEmail(ctx, userID)
	if err != nil {
		return ProcessResult{}, err
	}
	storedEmail = strings.TrimSpace(storedEmail)
	if storedEmail == "" {
		return s.rejectAgentReply(ctx, RejectUnknownUser, userID, "", nil, ticketID), nil
	}

	ticket, err := s.router.store.GetTicket(ctx, ticketID)
	if err != nil {
		return ProcessResult{}, err
	}
	if ticket == nil {
		return s.rejectAgentReply(ctx, RejectTicketNotFound, userID, storedEmail, nil, ticketID), nil
	}

	if normalizeEmail(message.FromEmail) != normalizeEmail(storedEmail) {
		return s.rejectAgentReply(ctx, RejectSenderMismatch, userID, storedEmail, ticket, ticketID), nil
	}

	body, isNote := agentReplyBody(message)

	allowed, err := s.agents.Directory.CanReply(ctx, userID, ticket, isNote)
	if err != nil {
		return ProcessResult{}, err
	}
	if !allowed {
		return s.rejectAgentReply(ctx, RejectNoAccess, userID, storedEmail, ticket, ticketID), nil
	}

	if domains := s.settings.AgentRepliesAllowedDomains(ctx); len(domains) > 0 && !containsString(domains, message.FromDomain()) {
		return s.rejectAgentReply(ctx, RejectDomainNotAllowed, userID, storedEmail, ticket, ticketID), nil
	}

	if s.settings.AgentRepliesRequireAuthentication(ctx) {
		switch EvaluateSenderAuthentication(message.Authentication, message.FromDomain(), s.settings.TrustedAuthservIDs(ctx)) {
		case AuthPass:
		case AuthNotConfigured:
			return s.rejectAgentReply(ctx, RejectAuthenticationNotConfigured, userID, storedEmail, ticket, ticketID), nil
		default:
			return s.rejectAgentReply(ctx, RejectNotAuthenticated, userID, storedEmail, ticket, ticketID), nil
		}
	}

	if strings.TrimSpace(plainText(body)) == "" {
		return s.rejectAgentReply(ctx, RejectEmptyBody, userID, storedEmail, ticket, ticketID), nil
	}

	// Through the ticket writer (TicketService.AddReply), so the reply
	// fires reply.created and the customer is emailed exactly as for a
	// reply typed in the app. A note fires note.created and emails nobody.
	authorType := "User"
	reply, err := s.tickets.AddReply(ctx, ticket.ID, body, &authorType, &userID, isNote)
	if err != nil {
		return ProcessResult{}, err
	}
	if !isNote {
		s.reopenAfterReply(ctx, ticket, ReplyKindAgent, &userID)
	}
	s.logf("[InboundEmailService] agent email reply posted on ticket #%d (reply #%d, internal note %t)", ticket.ID, reply.ID, isNote)
	return ProcessResult{
		Outcome:                    OutcomeRepliedToExisting,
		TicketID:                   ticket.ID,
		ReplyID:                    reply.ID,
		InternalNote:               isNote,
		PendingAttachmentDownloads: pendingDownloads(message),
	}, nil
}

// rejectAgentReply logs a rejection and tells the staff member at their
// stored address (rate-limited), unless the reason sends no notice, the
// notices are off, or no notifier is set.
func (s *InboundEmailService) rejectAgentReply(ctx context.Context, reason string, userID models.UserID, storedEmail string, ticket *models.Ticket, ticketID int64) ProcessResult {
	if ticket != nil {
		ticketID = ticket.ID
	}
	s.logf("[InboundEmailService] agent email reply rejected: %s (ticket #%d, user %q)", reason, ticketID, string(userID))
	result := ProcessResult{Outcome: OutcomeRejected, Reason: reason}
	if ticket != nil {
		result.TicketID = ticket.ID
	}

	if reason == RejectInvalidAddress || reason == RejectUnknownUser || storedEmail == "" ||
		s.agents == nil || s.agents.Notifier == nil || !s.settings.AgentRepliesNotifyOnRejection(ctx) {
		return result
	}

	// A loop of rejections (a misconfigured forwarder, say) sends at most
	// a few notices an hour per person.
	count, _, err := s.agents.Limiter.Hit(ctx, "escalated:agent-reply-rejected:"+string(userID), time.Hour)
	if err != nil {
		s.logf("[InboundEmailService] counting rejection notices for user %q: %v", string(userID), err)
		return result
	}
	if count > RejectionNoticesPerHour {
		s.logf("[InboundEmailService] rejection notice to user %q rate-limited", string(userID))
		return result
	}
	if err := s.agents.Notifier.AgentReplyRejected(ctx, AgentReplyRejection{
		To:       storedEmail,
		UserID:   userID,
		Ticket:   ticket,
		TicketID: ticketID,
		Reason:   reason,
	}); err != nil {
		s.logf("[InboundEmailService] sending the rejection notice to user %q: %v", string(userID), err)
	}
	return result
}

// reopenAfterReply reopens a resolved or closed ticket after an emailed
// reply, as the reopen setting for this kind of reply says: always
// (resolved or closed), resolved_only, or never. A refused or failed
// transition is logged; the reply has already been posted.
func (s *InboundEmailService) reopenAfterReply(ctx context.Context, ticket *models.Ticket, kind string, causerID *models.UserID) {
	reopen := false
	switch s.settings.ReopenOnReply(ctx, kind) {
	case ReopenAlways:
		reopen = ticket.Status == models.StatusResolved || ticket.Status == models.StatusClosed
	case ReopenResolvedOnly:
		reopen = ticket.Status == models.StatusResolved
	}
	if !reopen {
		return
	}
	if err := s.tickets.ChangeStatus(ctx, ticket.ID, models.StatusReopened, causerID); err != nil {
		log.Printf("[InboundEmailService] could not reopen ticket #%d from inbound email reply: %v", ticket.ID, err)
	}
}

// agentReplyBody is the text to post for an agent's emailed reply, with
// quoted history cut, and whether it is an internal note. A plain-text part
// is preferred; an HTML-only reply is cut, then cleaned to a short list of
// formatting tags.
func agentReplyBody(message InboundMessage) (string, bool) {
	if message.BodyText != "" {
		return extractNoteCommand(StripQuotedText(message.BodyText, false))
	}
	if message.BodyHTML != "" {
		stripped := StripQuotedHTML(message.BodyHTML, false)
		body, isNote := extractNoteCommandFromHTML(stripped)
		return SanitizeReplyHTML(body), isNote
	}
	return "", false
}

func extractNoteCommand(text string) (string, bool) {
	lines := lineBreakPattern.Split(text, -1)
	for i, line := range lines {
		if strings.Trim(line, phpTrimChars) == "" {
			continue
		}
		if !strings.EqualFold(strings.Trim(line, phpTrimChars), NoteCommand) {
			return text, false
		}
		rest := append(append([]string{}, lines[:i]...), lines[i+1:]...)
		return strings.Trim(strings.Join(rest, "\n"), phpTrimChars), true
	}
	return text, false
}

var (
	htmlBreakPattern   = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|li|h[1-6])>`)
	htmlTagPattern     = regexp.MustCompile(`<[^>]*>`)
	htmlNoteCmdPattern = regexp.MustCompile(`(?i)` + regexp.QuoteMeta(NoteCommand) + `\s*(<br\s*/?>)?`)
)

func extractNoteCommandFromHTML(body string) (string, bool) {
	plain := html.UnescapeString(htmlTagPattern.ReplaceAllString(htmlBreakPattern.ReplaceAllString(body, "\n"), ""))
	if _, isNote := extractNoteCommand(plain); !isNote {
		return body, false
	}
	loc := htmlNoteCmdPattern.FindStringIndex(body)
	if loc == nil {
		return body, false
	}
	return body[:loc[0]] + body[loc[1]:], true
}

// plainText is the visible text of a reply body (tags removed, entities
// decoded), for the empty check.
func plainText(body string) string {
	return html.UnescapeString(htmlTagPattern.ReplaceAllString(body, ""))
}

// replyAllowedTags are the elements an HTML-only agent reply keeps, as the
// reference implementation's allow list. Others are unwrapped (their text
// kept); script, style and similar are dropped with their content.
var replyAllowedTags = map[atom.Atom]bool{
	atom.P: true, atom.Br: true, atom.B: true, atom.Strong: true, atom.I: true, atom.Em: true, atom.U: true,
	atom.A: true, atom.Ul: true, atom.Ol: true, atom.Li: true, atom.H1: true, atom.H2: true, atom.H3: true,
	atom.H4: true, atom.H5: true, atom.H6: true, atom.Blockquote: true, atom.Pre: true, atom.Code: true,
	atom.Table: true, atom.Thead: true, atom.Tbody: true, atom.Tr: true, atom.Th: true, atom.Td: true,
	atom.Img: true, atom.Hr: true, atom.Div: true, atom.Span: true, atom.Sub: true, atom.Sup: true,
}

var replyDroppedTags = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Iframe: true, atom.Object: true, atom.Embed: true,
	atom.Head: true, atom.Title: true, atom.Template: true, atom.Noscript: true, atom.Svg: true, atom.Math: true,
}

// SanitizeReplyHTML keeps only simple formatting from an emailed HTML
// reply: the allowed tags, with href on links and src and alt on images
// (http, https and mailto URLs only). Every other attribute is removed.
func SanitizeReplyHTML(body string) string {
	if strings.TrimSpace(body) == "" {
		return body
	}
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return html.EscapeString(body)
	}
	root := findElement(doc, atom.Body)
	if root == nil {
		return ""
	}
	var out strings.Builder
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			switch c.Type {
			case html.TextNode:
				out.WriteString(html.EscapeString(c.Data))
			case html.ElementNode:
				if replyDroppedTags[c.DataAtom] {
					continue
				}
				if !replyAllowedTags[c.DataAtom] {
					walk(c)
					continue
				}
				out.WriteString("<" + c.Data)
				for _, a := range c.Attr {
					key := strings.ToLower(a.Key)
					keep := (c.DataAtom == atom.A && key == "href" && safeURL(a.Val)) ||
						(c.DataAtom == atom.Img && key == "src" && safeURL(a.Val)) ||
						(c.DataAtom == atom.Img && key == "alt")
					if keep {
						out.WriteString(" " + key + `="` + html.EscapeString(a.Val) + `"`)
					}
				}
				out.WriteString(">")
				if c.DataAtom == atom.Br || c.DataAtom == atom.Hr || c.DataAtom == atom.Img {
					continue
				}
				walk(c)
				out.WriteString("</" + c.Data + ">")
			}
		}
	}
	walk(root)
	return strings.TrimSpace(out.String())
}

func safeURL(value string) bool {
	v := strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") || strings.HasPrefix(v, "mailto:")
}
