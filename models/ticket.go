package models

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Ticket status constants.
const (
	StatusOpen              = 0
	StatusInProgress        = 1
	StatusWaitingOnCustomer = 2
	StatusWaitingOnAgent    = 3
	StatusEscalated         = 4
	StatusResolved          = 5
	StatusClosed            = 6
	StatusReopened          = 7
	StatusSnoozed           = 8
)

// StatusEndsResolution reports whether status stops the resolution clock:
// resolved or closed. Moving a ticket from one of these to any other status
// reopens it, which clears ResolvedAt and ClosedAt (escalated-laravel's
// markReopened).
func StatusEndsResolution(status int) bool {
	return status == StatusResolved || status == StatusClosed
}

// StatusName maps status integers to human-readable names.
var StatusName = map[int]string{
	StatusOpen:              "open",
	StatusInProgress:        "in_progress",
	StatusWaitingOnCustomer: "waiting_on_customer",
	StatusWaitingOnAgent:    "waiting_on_agent",
	StatusEscalated:         "escalated",
	StatusResolved:          "resolved",
	StatusClosed:            "closed",
	StatusReopened:          "reopened",
	StatusSnoozed:           "snoozed",
}

// Ticket priority constants.
const (
	PriorityLow      = 0
	PriorityMedium   = 1
	PriorityHigh     = 2
	PriorityUrgent   = 3
	PriorityCritical = 4
)

// PriorityName maps priority integers to human-readable names.
var PriorityName = map[int]string{
	PriorityLow:      "low",
	PriorityMedium:   "medium",
	PriorityHigh:     "high",
	PriorityUrgent:   "urgent",
	PriorityCritical: "critical",
}

// Valid ticket types.
var TicketTypes = []string{"question", "problem", "incident", "task"}

// Ticket represents a support ticket.
type Ticket struct {
	AccountType *string `json:"account_type,omitempty"`
	AccountID   *string `json:"account_id,omitempty"`
	ID          int64   `json:"id"`
	Reference   string  `json:"reference"`
	Subject     string  `json:"subject"`
	Description string  `json:"description"`
	Status      int     `json:"status"`
	Priority    int     `json:"priority"`
	TicketType  string  `json:"ticket_type"`

	// Requester (polymorphic in Rails — here we use type+id strings)
	RequesterType *string `json:"requester_type,omitempty"`
	RequesterID   *UserID `json:"requester_id,omitempty"`

	// Guest ticket fields (Pattern A, preserved for backwards compat)
	GuestName  *string `json:"guest_name,omitempty"`
	GuestEmail *string `json:"guest_email,omitempty"`
	// GuestToken is a bearer credential; never serialized. The guest flows
	// that hand it to its owner name it explicitly.
	GuestToken *string `json:"-"`

	// First-class Contact FK (Pattern B convergence). Populated for
	// new public submissions; backfilled from GuestEmail for existing
	// rows. Nullable — host-app user tickets leave it nil.
	ContactID *int64 `json:"contact_id,omitempty"`

	// Assignee
	AssignedTo *UserID `json:"assigned_to,omitempty"`

	// Relationships
	DepartmentID *int64 `json:"department_id,omitempty"`
	SLAPolicyID  *int64 `json:"sla_policy_id,omitempty"`
	MergedIntoID *int64 `json:"merged_into_id,omitempty"`
	SplitFromID  *int64 `json:"split_from_id,omitempty"`

	// TicketStatusID is the custom status (ticket_statuses row) the ticket is
	// in, if any. Status still holds the built-in status (the custom status's
	// category anchor); setting a built-in status clears this. Not serialised:
	// staff views add custom_status, customer views never show it.
	TicketStatusID *int64 `json:"-"`

	// Snooze fields
	SnoozedUntil       *time.Time `json:"snoozed_until,omitempty"`
	SnoozedBy          *UserID    `json:"snoozed_by,omitempty"`
	StatusBeforeSnooze *int       `json:"status_before_snooze,omitempty"`

	// SLA tracking
	SLAFirstResponseDueAt *time.Time `json:"sla_first_response_due_at,omitempty"`
	SLAResolutionDueAt    *time.Time `json:"sla_resolution_due_at,omitempty"`
	SLABreached           bool       `json:"sla_breached"`

	// Timestamps
	FirstResponseAt *time.Time `json:"first_response_at,omitempty"`
	ResolvedAt      *time.Time `json:"resolved_at,omitempty"`
	ClosedAt        *time.Time `json:"closed_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`

	// Chat fields
	Channel      *string    `json:"channel,omitempty"`
	ChatEndedAt  *time.Time `json:"chat_ended_at,omitempty"`
	ChatMetadata JSONText   `json:"chat_metadata,omitempty"`

	// Metadata stored as JSON
	Metadata JSONText `json:"metadata,omitempty"`

	// Loaded relationships (not persisted directly)
	Department  *Department  `json:"department,omitempty"`
	SLAPolicy   *SLAPolicy   `json:"sla_policy,omitempty"`
	Tags        []Tag        `json:"tags,omitempty"`
	Replies     []Reply      `json:"replies,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`

	// Computed fields (populated at serialization time, not persisted)
	RequesterName        *string         `json:"requester_name,omitempty"`
	RequesterEmail       *string         `json:"requester_email,omitempty"`
	LastReplyAt          *time.Time      `json:"last_reply_at,omitempty"`
	LastReplyAuthor      *string         `json:"last_reply_author,omitempty"`
	IsLiveChatFlag       bool            `json:"is_live_chat"`
	IsSnoozedFlag        bool            `json:"is_snoozed"`
	ChatSessionID        *int64          `json:"chat_session_id,omitempty"`
	ChatStartedAt        *time.Time      `json:"chat_started_at,omitempty"`
	ChatMessages         []ChatMessage   `json:"chat_messages,omitempty"`
	RequesterTicketCount *int            `json:"requester_ticket_count,omitempty"`
	RelatedTickets       []RelatedTicket `json:"related_tickets,omitempty"`

	// CustomActions holds host-defined custom ticket actions visible for this
	// ticket/user (each with key, label, variant, confirmation, disabled,
	// metadata, url, method). Populated by the handler at serialization time.
	CustomActions []map[string]any `json:"custom_actions,omitempty"`

	// Subjects are host-app entities this ticket is about (Project, Customer, …),
	// distinct from the requester and the subject line. Populated at serialization.
	Subjects []TicketSubjectView `json:"subjects,omitempty"`
}

// PopulateComputedOpts holds optional data used to populate computed fields.
type PopulateComputedOpts struct {
	ChatSession          *ChatSession
	ChatMessages         []ChatMessage
	RequesterTicketCount *int
	RelatedTickets       []RelatedTicket
}

// PopulateComputed fills the computed JSON fields from existing ticket and
// reply data so the frontend receives the values it expects.
func (t *Ticket) PopulateComputed(replies []*Reply) {
	// requester_name / requester_email: prefer guest fields, fall back to
	// RequesterType-based lookup (handled by the caller if needed).
	if t.GuestName != nil {
		t.RequesterName = t.GuestName
	}
	if t.GuestEmail != nil {
		t.RequesterEmail = t.GuestEmail
	}

	// last_reply_at / last_reply_author: find the most recent reply.
	if len(replies) > 0 {
		var latest *Reply
		for _, r := range replies {
			if latest == nil || r.CreatedAt.After(latest.CreatedAt) {
				latest = r
			}
		}
		if latest != nil {
			t.LastReplyAt = &latest.CreatedAt
			if latest.AuthorName != nil {
				t.LastReplyAuthor = latest.AuthorName
			}
		}
	}

	// is_live_chat
	t.IsLiveChatFlag = t.IsLiveChat()

	// is_snoozed: snoozed_until is set and in the future
	t.IsSnoozedFlag = t.SnoozedUntil != nil && t.SnoozedUntil.After(time.Now())
}

// PopulateComputedFull calls PopulateComputed and also fills chat, requester
// count, and related ticket fields from the provided options.
func (t *Ticket) PopulateComputedFull(replies []*Reply, opts PopulateComputedOpts) {
	t.PopulateComputed(replies)

	if opts.ChatSession != nil {
		t.ChatSessionID = &opts.ChatSession.ID
		t.ChatStartedAt = &opts.ChatSession.CreatedAt
		// Prefer the session-level metadata; fall back to ticket ChatMetadata.
		t.ChatMetadata = opts.ChatSession.Metadata()
	}

	if len(opts.ChatMessages) > 0 {
		t.ChatMessages = opts.ChatMessages
	}

	if opts.RequesterTicketCount != nil {
		t.RequesterTicketCount = opts.RequesterTicketCount
	}

	if len(opts.RelatedTickets) > 0 {
		t.RelatedTickets = opts.RelatedTickets
	}
}

// SLAAtRiskWindow is how close a due SLA target has to be for an open
// ticket to count as at risk (TicketFilters.SLAAtRisk).
const SLAAtRiskWindow = 60 * time.Minute

// OpenStatusSQL is the open statuses (IsOpen) as a SQL list, "(0,1,...)".
func OpenStatusSQL() string {
	var ids []string
	for _, status := range []int{StatusOpen, StatusInProgress, StatusWaitingOnCustomer, StatusWaitingOnAgent, StatusEscalated, StatusResolved, StatusClosed, StatusReopened, StatusSnoozed} {
		if (&Ticket{Status: status}).IsOpen() {
			ids = append(ids, strconv.Itoa(status))
		}
	}
	return "(" + strings.Join(ids, ",") + ")"
}

// IsOpen returns true if the ticket is in an open state.
func (t *Ticket) IsOpen() bool {
	switch t.Status {
	case StatusOpen, StatusInProgress, StatusWaitingOnCustomer,
		StatusWaitingOnAgent, StatusEscalated, StatusReopened:
		return true
	}
	return false
}

// IsSnoozed returns true if the ticket is currently snoozed.
func (t *Ticket) IsSnoozed() bool {
	return t.Status == StatusSnoozed && t.SnoozedUntil != nil
}

// IsLiveChat returns true if this ticket originated from a live chat.
func (t *Ticket) IsLiveChat() bool {
	return t.Channel != nil && *t.Channel == ChannelChat
}

// IsChatActive returns true if this is an active live chat session.
func (t *Ticket) IsChatActive() bool {
	return t.IsLiveChat() && t.Status == StatusLive && t.ChatEndedAt == nil
}

// IsGuest returns true if this is a guest ticket (no authenticated requester).
func (t *Ticket) IsGuest() bool {
	return t.RequesterType == nil && t.GuestToken != nil
}

// StatusString returns the human-readable status name.
func (t *Ticket) StatusString() string {
	if name, ok := StatusName[t.Status]; ok {
		return name
	}
	return "unknown"
}

// PriorityString returns the human-readable priority name.
func (t *Ticket) PriorityString() string {
	if name, ok := PriorityName[t.Priority]; ok {
		return name
	}
	return "unknown"
}

// SLAFirstResponseBreached returns true if first response SLA is breached.
func (t *Ticket) SLAFirstResponseBreached() bool {
	if t.SLAFirstResponseDueAt == nil || t.FirstResponseAt != nil {
		return false
	}
	return time.Now().After(*t.SLAFirstResponseDueAt)
}

// SLAResolutionBreached returns true if resolution SLA is breached.
func (t *Ticket) SLAResolutionBreached() bool {
	if t.SLAResolutionDueAt == nil || t.ResolvedAt != nil {
		return false
	}
	return time.Now().After(*t.SLAResolutionDueAt)
}

// TimeToFirstResponse returns the duration from creation to first response, or zero if not yet responded.
func (t *Ticket) TimeToFirstResponse() time.Duration {
	if t.FirstResponseAt == nil {
		return 0
	}
	return t.FirstResponseAt.Sub(t.CreatedAt)
}

// TimeToResolution returns the duration from creation to resolution, or zero if not yet resolved.
func (t *Ticket) TimeToResolution() time.Duration {
	if t.ResolvedAt == nil {
		return 0
	}
	return t.ResolvedAt.Sub(t.CreatedAt)
}

// referenceAlphabet is Crockford's base32: the digits and the uppercase letters
// without I, L, O and U, so a reference read aloud or copied by hand has no
// 1/I/L or 0/O to mix up. Every character is inside the inbound subject-tag
// pattern `[0-9A-Z-]`.
const referenceAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// GenerateReference creates a ticket reference: the prefix ("ESC" when empty),
// the year and month, and 8 characters of Crockford base32 carrying 40 random
// bits, e.g. "ESC-2609-7KQ2M9XH".
//
// The reference is random, so it can match one already stored; the stores'
// CreateTicket retries under a fresh reference when it does. References
// written before, with six hex characters, are stored as they are and keep
// resolving.
//
// A reference identifies a ticket. It is not a secret and must never be used
// as one: use GenerateGuestToken for bearer access.
func GenerateReference(prefix string) string {
	var random [5]byte
	// crypto/rand.Read does not return an error: it crashes the program if the
	// operating system cannot supply randomness.
	_, _ = rand.Read(random[:])
	return formatReference(prefix, time.Now(), random)
}

// formatReference is the deterministic half of GenerateReference: each 5-bit
// group of the 40 random bits becomes one character.
func formatReference(prefix string, now time.Time, random [5]byte) string {
	if prefix == "" {
		prefix = "ESC"
	}

	bits := uint64(random[0])<<32 | uint64(random[1])<<24 | uint64(random[2])<<16 |
		uint64(random[3])<<8 | uint64(random[4])

	var suffix [8]byte
	for i := len(suffix) - 1; i >= 0; i-- {
		suffix[i] = referenceAlphabet[bits&0x1f]
		bits >>= 5
	}

	return prefix + "-" + now.Format("0601") + "-" + string(suffix[:])
}

// RelatedTicket is a lightweight representation of a linked ticket.
type RelatedTicket struct {
	ID        int64  `json:"id"`
	Reference string `json:"reference"`
	Subject   string `json:"subject"`
	Status    int    `json:"status"`
}

// GenerateGuestToken creates a high-entropy bearer token for guest ticket access.
func GenerateGuestToken() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", fmt.Errorf("generating guest token: %w", err)
	}
	return "GT-" + base64.RawURLEncoding.EncodeToString(b), nil
}

// TicketFilters holds query parameters for listing tickets.
type TicketFilters struct {
	AccountType *string
	AccountID   *string
	Status      *int `json:"status,omitempty"`
	// TicketStatusID keeps tickets in one custom status.
	TicketStatusID *int64  `json:"ticket_status_id,omitempty"`
	Priority       *int    `json:"priority,omitempty"`
	TicketType     *string `json:"ticket_type,omitempty"`
	DepartmentID   *int64  `json:"department_id,omitempty"`
	AssignedTo     *UserID `json:"assigned_to,omitempty"`
	RequesterID    *UserID `json:"requester_id,omitempty"`
	Search         string  `json:"search,omitempty"`
	SLABreached    *bool   `json:"sla_breached,omitempty"`
	Unassigned     bool    `json:"unassigned,omitempty"`
	// ExcludeSnoozed leaves snoozed tickets out.
	ExcludeSnoozed bool `json:"exclude_snoozed,omitempty"`

	// Open keeps unresolved, unsnoozed tickets (Ticket.IsOpen).
	Open bool `json:"open,omitempty"`
	// SLAAtRisk keeps open tickets whose SLA is breached, or whose first
	// response (still unsent) or resolution falls due before SLAAtRiskBy.
	SLAAtRisk   bool       `json:"sla_at_risk,omitempty"`
	SLAAtRiskBy *time.Time `json:"-"`
	// ResolvedSince keeps tickets resolved at or after this instant.
	ResolvedSince *time.Time `json:"resolved_since,omitempty"`
	// UpdatedSince keeps tickets updated at or after this instant.
	UpdatedSince *time.Time `json:"updated_since,omitempty"`
	// UnreadFor keeps the tickets unread for this agent: marked unread, or
	// with customer activity after the agent last read them (the agent
	// inbox's unread counts, ADR 2026-11-05-agent-panel-data).
	UnreadFor UserID `json:"-"`

	// CountOnly asks ListTickets for the total alone: it returns no tickets
	// and skips the page query.
	CountOnly bool `json:"-"`

	// Pagination
	Limit  int `json:"limit"`
	Offset int `json:"offset"`

	// Sorting
	SortBy    string `json:"sort_by"`
	SortOrder string `json:"sort_order"` // "asc" or "desc"
}
