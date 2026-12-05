// Package services contains business logic that sits between handlers and the store.
package services

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/store"
)

// TicketService handles ticket lifecycle operations.
type TicketService struct {
	store store.Store

	// Webhooks, when set, receives outbound webhook events for the ticket
	// lifecycle (created, reply/note created, status changed, assigned). It is
	// wired by the router after construction, mirroring how the Laravel port
	// dispatches domain events to the WebhookDispatcher. Left nil in tests and
	// hosts without the webhooks subsystem, in which case dispatch is a no-op.
	Webhooks *WebhookDispatcher

	// Workflows, when set, runs event-driven admin Workflows for the ticket
	// lifecycle at the same sites webhooks fire (created, reply, status changed,
	// assigned). Wired by the router after construction, mirroring the Laravel
	// ProcessWorkflows listener. Left nil in tests and hosts that do not enable
	// workflows, in which case the run is a no-op.
	Workflows *WorkflowRunner

	// Notifications, when set, emails requesters and agents about the
	// ticket lifecycle (see Notifier). Nil sends nothing.
	Notifications *Notifier

	// Statuses, when set, lets status inputs name a custom status by slug
	// (ChangeStatusValue). Nil accepts the built-in statuses only.
	Statuses *TicketStatusService

	// Plugins, when set, receives every canonical domain event after the
	// change is saved, for active plugins' actions (plugins.Host). Nil
	// delivers nothing.
	Plugins PluginEventSink

	// Panel, when set, keeps the agent panel's data up to date: unread
	// markers and the agents' in-app notifications (ADR
	// 2026-11-05-agent-panel-data). Nil keeps none.
	Panel *AgentPanel
}

// PluginEventSink receives the canonical domain events for plugins. It must
// not block: plugins.Host delivers in the background.
type PluginEventSink interface {
	// TicketEvent is a ticket event; extra holds the event's own keys
	// (agent_id, old_status, tag, chat, ...).
	TicketEvent(event string, t *models.Ticket, extra map[string]any)
	// ReplyEvent is reply.created or note.created.
	ReplyEvent(event string, t *models.Ticket, r *models.Reply)
}

// NewTicketService creates a new TicketService.
func NewTicketService(s store.Store) *TicketService {
	return &TicketService{store: s}
}

// CreateTicketInput holds the fields needed to create a ticket.
type CreateTicketInput struct {
	Subject       string
	Description   string
	Priority      int
	TicketType    string
	RequesterType *string
	RequesterID   *models.UserID
	GuestName     *string
	GuestEmail    *string
	DepartmentID  *int64
	// Metadata is stored on the ticket's metadata column as given (nil
	// leaves it empty).
	Metadata models.JSONText
}

// Create creates a new ticket, applies SLA targets, and records a creation activity.
func (ts *TicketService) Create(ctx context.Context, in CreateTicketInput) (*models.Ticket, error) {
	t := &models.Ticket{
		Subject:       in.Subject,
		Description:   in.Description,
		Status:        models.StatusOpen,
		Priority:      in.Priority,
		TicketType:    in.TicketType,
		RequesterType: in.RequesterType,
		RequesterID:   in.RequesterID,
		GuestName:     in.GuestName,
		GuestEmail:    in.GuestEmail,
		DepartmentID:  in.DepartmentID,
		Metadata:      in.Metadata,
	}

	if t.TicketType == "" {
		t.TicketType = "question"
	}

	// Generate guest token for unauthenticated tickets
	if t.RequesterType == nil && t.GuestEmail != nil {
		token, err := models.GenerateGuestToken()
		if err != nil {
			return nil, err
		}
		t.GuestToken = &token
	}

	// Dedupe repeat guests by email (Pattern B) and link the ticket
	// to the resolved Contact. Inline guest_* fields remain set for
	// the backwards-compat dual-read period. Any store error is
	// non-fatal — ticket creation must never block on the Contact
	// lookup.
	if t.RequesterType == nil && t.GuestEmail != nil && *t.GuestEmail != "" {
		name := ""
		if t.GuestName != nil {
			name = *t.GuestName
		}
		if contact, err := ts.resolveContact(ctx, *t.GuestEmail, name); err == nil && contact != nil {
			t.ContactID = &contact.ID
		}
	}

	if access := store.AccessFor(ts.store); access != nil && access.Options.TargetedSLAs {
		t.CreatedAt = time.Now()
	}
	// Apply SLA policy
	if err := ts.applySLA(ctx, t); err != nil {
		// SLA errors are non-fatal — log and continue
		_ = err
	}

	if err := ts.store.CreateTicket(ctx, t); err != nil {
		return nil, fmt.Errorf("creating ticket: %w", err)
	}

	// Record activity
	_ = ts.store.CreateActivity(ctx, &models.Activity{
		TicketID: t.ID,
		Action:   models.ActionTicketCreated,
	})

	if ts.Panel != nil {
		ts.Panel.TicketCreated(ctx, t)
	}

	ts.dispatchWebhook("ticket.created", ticketWebhookPayload(t))
	ts.runWorkflows(ctx, "ticket.created", t)
	ts.pluginEvent("ticket.created", t, nil)
	if ts.Notifications != nil {
		ts.Notifications.TicketCreatedContext(ctx, t)
	}

	return t, nil
}

// Get retrieves a ticket by ID with its tags loaded.
func (ts *TicketService) Get(ctx context.Context, id int64) (*models.Ticket, error) {
	t, err := ts.store.GetTicket(ctx, id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, nil
	}
	tags, err := ts.store.GetTicketTags(ctx, id)
	if err == nil {
		deref := make([]models.Tag, len(tags))
		for i, tg := range tags {
			deref[i] = *tg
		}
		t.Tags = deref
	}
	return t, nil
}

// Assign assigns a ticket to an agent and records the activity.
func (ts *TicketService) Assign(ctx context.Context, ticketID int64, agentID models.UserID, causerID *models.UserID) error {
	if access := store.AccessFor(ts.store); access != nil && !access.CanViewUser(ctx, agentID, ticketID, true) {
		return fmt.Errorf("agent cannot access ticket")
	}
	t, err := ts.store.GetTicket(ctx, ticketID)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("ticket %d not found", ticketID)
	}

	aid := agentID
	t.AssignedTo = &aid
	if t.Status == models.StatusOpen {
		// A built-in status replaces any custom one.
		t.Status = models.StatusInProgress
		t.TicketStatusID = nil
	}

	if err := ts.store.UpdateTicket(ctx, t); err != nil {
		return err
	}

	var causerType *string
	if causerID != nil {
		ct := "User"
		causerType = &ct
	}
	_ = ts.store.CreateActivity(ctx, &models.Activity{
		TicketID:   ticketID,
		Action:     models.ActionTicketAssigned,
		CauserType: causerType,
		CauserID:   causerID,
	})

	ts.announceAssigned(ctx, t, agentID, causerID)
	return nil
}

// announceAssigned fires ticket.assigned (webhooks, workflows, the assignee's
// email) and ticket.updated for an assignment already saved.
func (ts *TicketService) announceAssigned(ctx context.Context, t *models.Ticket, agentID models.UserID, causerID *models.UserID) {
	payload := ticketWebhookPayload(t)
	payload["agent_id"] = string(agentID)
	ts.dispatchWebhook("ticket.assigned", payload)
	ts.runWorkflows(ctx, "ticket.assigned", t)
	ts.pluginEvent("ticket.assigned", t, payload)
	if ts.Notifications != nil {
		ts.Notifications.TicketAssignedContext(ctx, t, agentID, causerID)
	}
	if ts.Panel != nil {
		ts.Panel.TicketEvent(ctx, "ticket.assigned", t, payload, causerID)
	}
	ts.emitUpdated(ctx, t)
}

// ChangeStatus sets a built-in status, records the activity and announces the
// change. It clears any custom status the ticket had.
func (ts *TicketService) ChangeStatus(ctx context.Context, ticketID int64, newStatus int, causerID *models.UserID) error {
	return ts.changeStatus(ctx, ticketID, newStatus, nil, causerID)
}

// SetCustomStatus gives the ticket a custom status: its built-in status
// becomes the status category's anchor through the same path as ChangeStatus
// (resolved_at/closed_at, activity, events, notifications, workflows), and
// ticket_status_id records the custom status. A move between custom statuses
// with the same anchor still saves and announces ticket.status_changed.
func (ts *TicketService) SetCustomStatus(ctx context.Context, ticketID int64, status *models.TicketStatus, causerID *models.UserID) error {
	if status == nil || status.IsSystem {
		return ErrInvalidStatus
	}
	return ts.changeStatus(ctx, ticketID, models.CategoryAnchor(status.Category), status, causerID)
}

// ChangeStatusValue sets the status a status input names: a built-in status
// (slug or integer) or a custom status's slug. ErrInvalidStatus for anything
// else.
func (ts *TicketService) ChangeStatusValue(ctx context.Context, ticketID int64, value any, causerID *models.UserID) error {
	status, custom, ok, err := ts.Statuses.Resolve(ctx, value)
	if err != nil {
		return err
	}
	if !ok {
		return ErrInvalidStatus
	}
	if custom != nil {
		return ts.SetCustomStatus(ctx, ticketID, custom, causerID)
	}
	return ts.ChangeStatus(ctx, ticketID, status, causerID)
}

// ResolveStatus reads a status input as ChangeStatusValue does, without
// changing anything.
func (ts *TicketService) ResolveStatus(ctx context.Context, value any) (status int, custom *models.TicketStatus, ok bool, err error) {
	return ts.Statuses.Resolve(ctx, value)
}

func (ts *TicketService) changeStatus(ctx context.Context, ticketID int64, newStatus int, custom *models.TicketStatus, causerID *models.UserID) error {
	t, err := ts.store.GetTicket(ctx, ticketID)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("ticket %d not found", ticketID)
	}

	oldStatus := t.Status
	oldCustomID := t.TicketStatusID
	t.Status = newStatus
	t.TicketStatusID = nil
	if custom != nil {
		id := custom.ID
		t.TicketStatusID = &id
	}

	now := time.Now()
	if newStatus == models.StatusResolved && t.ResolvedAt == nil {
		t.ResolvedAt = &now
	}
	if newStatus == models.StatusClosed && t.ClosedAt == nil {
		t.ClosedAt = &now
	}
	// Any other status reopens the ticket: its resolution clock runs again.
	if !models.StatusEndsResolution(newStatus) {
		t.ResolvedAt = nil
		t.ClosedAt = nil
	}

	if err := ts.store.UpdateTicket(ctx, t); err != nil {
		return err
	}

	oldCustom := ts.customStatus(ctx, oldCustomID, custom)
	activity := map[string]string{
		"from": models.StatusName[oldStatus],
		"to":   models.StatusName[newStatus],
	}
	if oldCustom != nil {
		activity["from_custom_status"] = oldCustom.Slug
	}
	if custom != nil {
		activity["to_custom_status"] = custom.Slug
	}
	details, _ := json.Marshal(activity)
	var causerType *string
	if causerID != nil {
		ct := "User"
		causerType = &ct
	}
	_ = ts.store.CreateActivity(ctx, &models.Activity{
		TicketID:   ticketID,
		Action:     models.ActionStatusChanged,
		CauserType: causerType,
		CauserID:   causerID,
		Details:    details,
	})

	payload := ticketWebhookPayload(t)
	// The payload is an open map: the custom statuses and categories go
	// beside the existing keys, which keep their values.
	payload["old_custom_status"] = customSlug(oldCustom)
	payload["new_custom_status"] = customSlug(custom)
	payload["old_category"] = StatusCategoryOf(&models.Ticket{Status: oldStatus}, oldCustom)
	payload["new_category"] = StatusCategoryOf(t, custom)
	ts.dispatchWebhook("ticket.status_changed", payload)
	ts.runWorkflows(ctx, "ticket.status_changed", t)
	pluginExtra := map[string]any{"old_status": models.StatusName[oldStatus], "new_status": models.StatusName[newStatus]}
	for k, v := range payload {
		pluginExtra[k] = v
	}
	ts.pluginEvent("ticket.status_changed", t, pluginExtra)
	// Faithful to the Laravel reference, which fires dedicated lifecycle
	// events (resolved/closed/reopened) in addition to the generic change.
	if event := statusLifecycleEvent(oldStatus, newStatus); event != "" {
		ts.dispatchWebhook(event, payload)
		ts.runWorkflows(ctx, event, t)
		ts.pluginEvent(event, t, nil)
	}
	if ts.Notifications != nil {
		ts.Notifications.StatusChangedContext(ctx, t, oldStatus, newStatus, causerID)
		if newStatus == models.StatusEscalated && oldStatus != newStatus {
			ts.Notifications.EscalatedContext(ctx, t)
		}
	}
	ts.emitUpdated(ctx, t)

	return nil
}

// customStatus loads the custom status with id (the one being set when it is
// that one). Nil when id is nil or the status is gone.
func (ts *TicketService) customStatus(ctx context.Context, id *int64, setting *models.TicketStatus) *models.TicketStatus {
	if id == nil {
		return nil
	}
	if setting != nil && setting.ID == *id {
		return setting
	}
	found, err := ts.Statuses.ByIDs(ctx, []int64{*id})
	if err != nil {
		return nil
	}
	return found[*id]
}

func customSlug(st *models.TicketStatus) any {
	if st == nil {
		return nil
	}
	return st.Slug
}

// AddReply creates a reply on a ticket and records the activity.
func (ts *TicketService) AddReply(ctx context.Context, ticketID int64, body string, authorType *string, authorID *models.UserID, internal bool) (*models.Reply, error) {
	t, err := ts.store.GetTicket(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, fmt.Errorf("ticket %d not found", ticketID)
	}

	r := &models.Reply{
		TicketID:   ticketID,
		Body:       body,
		AuthorType: authorType,
		AuthorID:   authorID,
		IsInternal: internal,
	}

	if err := ts.store.CreateReply(ctx, r); err != nil {
		return nil, err
	}

	// Track first response
	if t.FirstResponseAt == nil && !internal && authorType != nil {
		now := time.Now()
		t.FirstResponseAt = &now
		_ = ts.store.UpdateTicket(ctx, t)
	}

	action := models.ActionReplyAdded
	if internal {
		action = models.ActionInternalNote
	}
	_ = ts.store.CreateActivity(ctx, &models.Activity{
		TicketID:   ticketID,
		Action:     action,
		CauserType: authorType,
		CauserID:   authorID,
	})

	// Public replies fire reply.created; internal notes fire note.created —
	// mirroring the Laravel ReplyCreated / InternalNoteAdded split. Both carry
	// the ticket ref plus the reply id and its internal-note flag.
	replyEvent := "reply.created"
	if internal {
		replyEvent = "note.created"
	}
	ts.dispatchWebhook(replyEvent, map[string]any{
		"ticket": map[string]any{
			"id":        t.ID,
			"reference": t.Reference,
		},
		"reply": map[string]any{
			"id":               r.ID,
			"is_internal_note": r.IsInternal,
		},
	})
	ts.runWorkflows(ctx, replyEvent, t)
	if ts.Plugins != nil {
		ts.Plugins.ReplyEvent(replyEvent, t, r)
	}
	if ts.Notifications != nil && !internal {
		ts.Notifications.ReplyCreatedContext(ctx, t, r)
	}
	if ts.Panel != nil && !internal {
		ts.Panel.ReplyCreated(ctx, t, r)
	}
	if ts.Panel != nil {
		ts.Panel.ReplyMentions(ctx, t, r)
	}

	return r, nil
}

// SplitTicketInput holds the fields needed to split a ticket from a reply.
type SplitTicketInput struct {
	TicketID int64
	ReplyID  int64
	Subject  string
	CauserID *models.UserID
}

// SplitTicket creates a new ticket from a reply on an existing ticket.
// The new ticket copies metadata from the original and records a link via SplitFromID.
func (ts *TicketService) SplitTicket(ctx context.Context, in SplitTicketInput) (*models.Ticket, error) {
	original, err := ts.store.GetTicket(ctx, in.TicketID)
	if err != nil {
		return nil, fmt.Errorf("fetching original ticket: %w", err)
	}
	if original == nil {
		return nil, fmt.Errorf("ticket %d not found", in.TicketID)
	}

	reply, err := ts.store.GetReply(ctx, in.ReplyID)
	if err != nil {
		return nil, fmt.Errorf("fetching reply: %w", err)
	}
	if reply == nil {
		return nil, fmt.Errorf("reply %d not found", in.ReplyID)
	}
	if reply.TicketID != in.TicketID {
		return nil, fmt.Errorf("reply %d does not belong to ticket %d", in.ReplyID, in.TicketID)
	}

	subject := in.Subject
	if subject == "" {
		subject = "Split from: " + original.Subject
	}

	newTicket := &models.Ticket{
		Subject:     subject,
		Description: reply.Body,
		Status:      models.StatusOpen,
		Priority:    original.Priority,
		TicketType:  original.TicketType,
		AccountType: original.AccountType, AccountID: original.AccountID,
		RequesterType: original.RequesterType,
		RequesterID:   original.RequesterID,
		GuestName:     original.GuestName,
		GuestEmail:    original.GuestEmail,
		DepartmentID:  original.DepartmentID,
		SplitFromID:   &original.ID,
	}

	if err := ts.store.CreateTicket(ctx, newTicket); err != nil {
		return nil, fmt.Errorf("creating split ticket: %w", err)
	}

	// Record activity on original ticket
	var causerType *string
	if in.CauserID != nil {
		ct := "User"
		causerType = &ct
	}
	details, _ := json.Marshal(map[string]any{
		"new_ticket_id":   newTicket.ID,
		"new_reference":   newTicket.Reference,
		"source_reply_id": in.ReplyID,
	})
	_ = ts.store.CreateActivity(ctx, &models.Activity{
		TicketID:   original.ID,
		Action:     models.ActionTicketSplit,
		CauserType: causerType,
		CauserID:   in.CauserID,
		Details:    details,
	})

	// Record activity on new ticket
	_ = ts.store.CreateActivity(ctx, &models.Activity{
		TicketID: newTicket.ID,
		Action:   models.ActionTicketCreated,
		Details:  details,
	})

	return newTicket, nil
}

// dispatchWebhook fires an outbound webhook event in the background so a slow
// subscriber never blocks the request path. A no-op when no dispatcher is set.
func (ts *TicketService) dispatchWebhook(event string, payload map[string]any) {
	if ts.Webhooks == nil {
		return
	}
	go ts.Webhooks.Dispatch(event, payload)
}

// pluginEvent hands a canonical ticket event to plugins. The webhook
// payload's own "ticket" summary is left out: plugins get the whole ticket.
func (ts *TicketService) pluginEvent(event string, t *models.Ticket, payload map[string]any) {
	if ts.Plugins == nil || t == nil {
		return
	}
	extra := map[string]any{}
	for k, v := range payload {
		if k != "ticket" {
			extra[k] = v
		}
	}
	snapshot := *t
	ts.Plugins.TicketEvent(event, &snapshot, extra)
}

// runWorkflows runs event-driven admin Workflows for the event in the background
// so a slow or failing workflow never blocks — or breaks — the ticket mutation
// that scheduled it (the runner recovers its own panics). A no-op when no runner
// is set. Mirrors dispatchWebhook.
//
// The run keeps ctx's values, not its cancellation: it goes on after the
// request that fired the event has finished.
func (ts *TicketService) runWorkflows(ctx context.Context, event string, t *models.Ticket) {
	if ts.Workflows == nil {
		return
	}
	go ts.Workflows.RunForEventContext(context.WithoutCancel(ctx), event, t)
}

// ticketWebhookPayload builds the standard ticket payload object, mirroring the
// Laravel DispatchWebhook listener (id, reference, subject, status, priority).
// Status and priority use their string names to match the PHP enum ->value.
func ticketWebhookPayload(t *models.Ticket) map[string]any {
	return map[string]any{
		"ticket": map[string]any{
			"id":        t.ID,
			"reference": t.Reference,
			"subject":   t.Subject,
			"status":    models.StatusName[t.Status],
			"priority":  models.PriorityName[t.Priority],
		},
	}
}

// statusLifecycleEvent maps a status transition to a dedicated lifecycle event
// name, or "" when the transition has no dedicated event.
func statusLifecycleEvent(oldStatus, newStatus int) string {
	if newStatus == oldStatus {
		return ""
	}
	switch newStatus {
	case models.StatusResolved:
		return "ticket.resolved"
	case models.StatusClosed:
		return "ticket.closed"
	case models.StatusReopened:
		return "ticket.reopened"
	case models.StatusEscalated:
		return "ticket.escalated"
	}
	return ""
}

func (ts *TicketService) applySLA(ctx context.Context, t *models.Ticket) error {
	if IsImporting(ctx) {
		return nil
	}
	// Try department default SLA, then global default
	var policy *models.SLAPolicy
	targeted := false
	if access := store.AccessFor(ts.store); access != nil {
		targeted = access.Options.TargetedSLAs
	}
	if targeted {
		policies, err := ts.store.ListSLAPolicies(ctx, true)
		if err != nil {
			return err
		}
		policy = selectTargetedPolicy(policies, t)
	}
	if !targeted && t.DepartmentID != nil {
		dept, err := ts.store.GetDepartment(ctx, *t.DepartmentID)
		if err == nil && dept != nil && dept.DefaultSLAPolicyID != nil {
			policy, _ = ts.store.GetSLAPolicy(ctx, *dept.DefaultSLAPolicyID)
		}
	}
	if policy == nil && !targeted {
		policy, _ = ts.store.GetDefaultSLAPolicy(ctx)
	}
	if policy == nil || (!targeted && (policy.DepartmentID != nil || policy.TicketType != nil)) {
		return nil
	}

	t.SLAPolicyID = &policy.ID
	base := time.Now()
	if targeted {
		if !t.CreatedAt.IsZero() {
			base = t.CreatedAt
		}
		t.SLAFirstResponseDueAt = nil
		t.SLAResolutionDueAt = nil
	}

	setSLADeadlines(ctx, ts.store, policy, t, base)

	return nil
}

// resolveContact finds or creates a Contact by email. The email is
// normalized (trim + lowercase) before lookup. If an existing row has
// a blank name and a non-blank name is provided, the existing row's
// name is updated in place.
//
// Mirrors the Pattern B reference impl used across the other
// framework PRs (see contact model's DecideContactAction helper).
func (ts *TicketService) resolveContact(ctx context.Context, email, name string) (*models.Contact, error) {
	normalized := models.NormalizeEmail(email)
	if normalized == "" {
		return nil, nil
	}

	existing, err := ts.store.GetContactByEmail(ctx, normalized)
	if err != nil {
		return nil, err
	}

	action := models.DecideContactAction(existing, name)
	switch action {
	case models.ContactActionReturnExisting:
		return existing, nil
	case models.ContactActionUpdateName:
		if err := ts.store.UpdateContactName(ctx, existing.ID, name); err != nil {
			return existing, nil // non-fatal
		}
		existing.Name = &name
		return existing, nil
	default: // create
		c := &models.Contact{Email: normalized}
		if name != "" {
			c.Name = &name
		}
		if err := ts.store.CreateContact(ctx, c); err != nil {
			return nil, err
		}
		return c, nil
	}
}
