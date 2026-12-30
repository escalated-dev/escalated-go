package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/store"
	"github.com/escalated-dev/escalated-go/ticketaccess"
)

// ChatSessionService handles live chat session lifecycle operations.
type ChatSessionService struct {
	store       store.Store
	routing     *ChatRoutingService
	broadcaster *Broadcaster

	// Tickets announces chat.started, chat.assigned, chat.transferred,
	// chat.message and chat.ended to outbound webhooks and workflows (ADR
	// 2026-10-21). The mounted routes set it; nil announces nothing.
	Tickets *TicketService
}

// NewChatSessionService creates a new ChatSessionService.
func NewChatSessionService(s store.Store, routing *ChatRoutingService, b *Broadcaster) *ChatSessionService {
	if b != nil {
		b.ConfigureTicketAccess(store.AccessFor(s))
	}
	return &ChatSessionService{
		store:       s,
		routing:     routing,
		broadcaster: b,
	}
}

// StartSessionInput holds the fields needed to start a new chat session.
type StartSessionInput struct {
	GuestName    string
	GuestEmail   string
	Subject      string
	Message      string
	PageURL      string
	VisitorIP    string
	VisitorUA    string
	DepartmentID *int64
	// Metadata holds sanitised host parameters from the embedding page. They
	// are stored on the chat ticket's metadata and added to its chat metadata.
	Metadata map[string]any
}

// StartSession creates a new ticket with channel=chat, status=live,
// and a ChatSession in waiting state. Attempts auto-routing.
func (cs *ChatSessionService) StartSession(ctx context.Context, in StartSessionInput) (*models.Ticket, *models.ChatSession, error) {
	channel := models.ChannelChat
	// The guest token is the bearer credential for the visitor's chat, so it
	// comes from the token generator and never the reference generator.
	guestToken, err := models.GenerateGuestToken()
	if err != nil {
		return nil, nil, err
	}

	subject := in.Subject
	if subject == "" {
		subject = "Live Chat"
	}

	chat := map[string]any{}
	for k, v := range in.Metadata {
		chat[k] = v
	}
	chat["started_at"] = time.Now().Format(time.RFC3339)
	if in.PageURL != "" || chat["page_url"] == nil {
		chat["page_url"] = in.PageURL
	}
	chatMeta, _ := json.Marshal(chat)
	var ticketMeta models.JSONText
	if len(in.Metadata) > 0 {
		ticketMeta, _ = json.Marshal(in.Metadata)
	}

	t := &models.Ticket{
		Subject:      subject,
		Description:  in.Message,
		Status:       models.StatusLive,
		Priority:     models.PriorityMedium,
		TicketType:   "question",
		Channel:      &channel,
		GuestName:    &in.GuestName,
		GuestEmail:   &in.GuestEmail,
		GuestToken:   &guestToken,
		DepartmentID: in.DepartmentID,
		ChatMetadata: chatMeta,
		Metadata:     ticketMeta,
	}

	if err := cs.store.CreateTicket(ctx, t); err != nil {
		return nil, nil, fmt.Errorf("creating chat ticket: %w", err)
	}

	now := time.Now()
	session := &models.ChatSession{
		TicketID:         t.ID,
		Status:           models.ChatStatusWaiting,
		VisitorIP:        strPtr(in.VisitorIP),
		VisitorUserAgent: strPtr(in.VisitorUA),
		VisitorPageURL:   strPtr(in.PageURL),
		LastActivityAt:   &now,
		CreatedAt:        now,
	}

	if err := cs.store.CreateChatSession(ctx, session); err != nil {
		return nil, nil, fmt.Errorf("creating chat session: %w", err)
	}
	cs.announce(ctx, "chat.started", session, t, nil)

	// Attempt auto-routing
	if agentID, err := cs.routing.FindAvailableAgentForTicket(ctx, t); err == nil && agentID != nil {
		_ = cs.AssignAgent(ctx, session, *agentID)
	}

	if cs.broadcaster != nil {
		_, _ = cs.broadcaster.Publish(AgentChannel(), "chat.session_started", map[string]any{
			"session_id":       session.ID,
			"ticket_id":        t.ID,
			"ticket_reference": t.Reference,
			"guest_name":       in.GuestName,
			"status":           session.StatusString(),
		})
	}

	return t, session, nil
}

// AssignAgent assigns an agent to a waiting chat session.
func (cs *ChatSessionService) AssignAgent(ctx context.Context, session *models.ChatSession, agentID models.UserID) error {
	if access := store.AccessFor(cs.store); access != nil && !access.CanViewUser(ctx, agentID, session.TicketID, true) {
		return fmt.Errorf("agent cannot access ticket")
	}

	now := time.Now()
	session.AgentID = &agentID
	session.Status = models.ChatStatusActive
	session.AgentJoinedAt = &now

	if err := cs.store.UpdateChatSession(ctx, session); err != nil {
		return fmt.Errorf("updating chat session: %w", err)
	}

	// Also assign the ticket
	t, err := cs.store.GetTicket(ctx, session.TicketID)
	if err == nil && t != nil {
		aid := agentID
		t.AssignedTo = &aid
		_ = cs.store.UpdateTicket(ctx, t)
	}
	cs.announce(ctx, "chat.assigned", session, t, nil)

	if cs.broadcaster != nil {
		_, _ = cs.broadcaster.Publish(TicketChannel(session.TicketID), "chat.agent_joined", map[string]any{
			"session_id": session.ID,
			"agent_id":   agentID,
		})
	}

	return nil
}

// ErrChatAgentCannotAccess is returned by TransferSession when the target
// agent cannot see the chat's ticket.
var ErrChatAgentCannotAccess = errors.New("the agent cannot access this chat")

// TransferSession hands a chat to another agent and/or department, as
// escalated-laravel's ChatSessionService::transferChat does. With an agent,
// the session and its ticket are reassigned to that agent. With a department,
// the ticket moves there; without an agent too, the chat goes back to the
// queue (unassigned, waiting) and routing picks an agent in its new
// department. A system note records the transfer on the ticket; it is
// internal, so the visitor's transcript does not show it. chat.transferred
// carries from_agent_id, to_agent_id and to_department_id.
func (cs *ChatSessionService) TransferSession(ctx context.Context, session *models.ChatSession, toAgentID *models.UserID, toDepartmentID *int64) error {
	if toAgentID == nil && toDepartmentID == nil {
		return fmt.Errorf("transfer needs an agent or a department")
	}
	if toAgentID != nil {
		if access := store.AccessFor(cs.store); access != nil {
			// With a department too, what counts is the ticket once it is there.
			allowed := false
			if toDepartmentID != nil {
				allowed = access.CanViewUserIn(ctx, *toAgentID, session.TicketID, *toDepartmentID, true)
			} else {
				allowed = access.CanViewUser(ctx, *toAgentID, session.TicketID, true)
			}
			if !allowed {
				return ErrChatAgentCannotAccess
			}
		}
	}

	t, err := cs.store.GetTicket(ctx, session.TicketID)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("chat ticket %d not found", session.TicketID)
	}

	fromAgentID := session.AgentID
	if toAgentID != nil {
		aid := *toAgentID
		session.AgentID = &aid
		t.AssignedTo = &aid
	}
	if toDepartmentID != nil {
		did := *toDepartmentID
		t.DepartmentID = &did
		if toAgentID == nil {
			session.AgentID = nil
			session.Status = models.ChatStatusWaiting
			t.AssignedTo = nil
		}
	}

	// Both or neither, with a store that can; the built-in ones do.
	if both, ok := cs.store.(interface {
		UpdateChatSessionAndTicket(context.Context, *models.ChatSession, *models.Ticket) error
	}); ok {
		if err := both.UpdateChatSessionAndTicket(ctx, session, t); err != nil {
			return fmt.Errorf("updating chat session and ticket: %w", err)
		}
	} else {
		if err := cs.store.UpdateChatSession(ctx, session); err != nil {
			return fmt.Errorf("updating chat session: %w", err)
		}
		if err := cs.store.UpdateTicket(ctx, t); err != nil {
			return fmt.Errorf("updating chat ticket: %w", err)
		}
	}

	var to []string
	if toAgentID != nil {
		to = append(to, "agent "+string(*toAgentID))
	}
	if toDepartmentID != nil {
		name := fmt.Sprintf("department %d", *toDepartmentID)
		if d, err := cs.store.GetDepartment(ctx, *toDepartmentID); err == nil && d != nil {
			name = "department " + d.Name
		}
		to = append(to, name)
	}
	// Part of the transfer, also when who made it cannot open the ticket in its
	// new department.
	_ = cs.store.CreateReply(ticketaccess.WithoutVisibility(ctx), &models.Reply{
		TicketID:   session.TicketID,
		Body:       "Chat transferred to " + strings.Join(to, " in ") + ".",
		IsInternal: true,
		IsSystem:   true,
	})

	extra := map[string]any{"from_agent_id": nil, "to_agent_id": nil, "to_department_id": nil}
	if fromAgentID != nil {
		extra["from_agent_id"] = *fromAgentID
	}
	if toAgentID != nil {
		extra["to_agent_id"] = *toAgentID
	}
	if toDepartmentID != nil {
		extra["to_department_id"] = *toDepartmentID
	}
	cs.announce(ctx, "chat.transferred", session, t, extra)

	if cs.broadcaster != nil {
		_, _ = cs.broadcaster.Publish(TicketChannel(session.TicketID), "chat.transferred", map[string]any{
			"session_id":       session.ID,
			"from_agent_id":    extra["from_agent_id"],
			"to_agent_id":      extra["to_agent_id"],
			"to_department_id": extra["to_department_id"],
		})
	}

	if toAgentID == nil && cs.routing != nil {
		if agentID, err := cs.routing.FindAvailableAgentForTicket(ctx, t); err == nil && agentID != nil {
			_ = cs.AssignAgent(ctx, session, *agentID)
		}
	}
	return nil
}

// SendMessage creates a reply on the chat ticket and broadcasts it.
func (cs *ChatSessionService) SendMessage(ctx context.Context, session *models.ChatSession, body string, authorType *string, authorID *models.UserID) error {
	r := &models.Reply{
		TicketID:   session.TicketID,
		Body:       body,
		AuthorType: authorType,
		AuthorID:   authorID,
		IsInternal: false,
	}

	if err := cs.store.CreateReply(ctx, r); err != nil {
		return fmt.Errorf("creating chat message: %w", err)
	}

	now := time.Now()
	session.LastActivityAt = &now
	_ = cs.store.UpdateChatSession(ctx, session)

	isAgent := authorType != nil
	author := "visitor"
	if isAgent {
		author = "agent"
	}
	cs.announce(ctx, "chat.message", session, nil, map[string]any{"reply_id": r.ID, "author_type": author})
	if cs.broadcaster != nil {
		_, _ = cs.broadcaster.Publish(TicketChannel(session.TicketID), "chat.message", map[string]any{
			"session_id": session.ID,
			"reply_id":   r.ID,
			"body":       r.Body,
			"is_agent":   isAgent,
			"created_at": r.CreatedAt,
		})
	}

	return nil
}

// EndSession ends a chat session and transitions the ticket to open. A nil
// causerID means the visitor ended it.
func (cs *ChatSessionService) EndSession(ctx context.Context, session *models.ChatSession, causerID *models.UserID) error {
	endedBy := "customer"
	if causerID != nil {
		endedBy = "agent"
	}
	return cs.endSession(ctx, session, causerID, endedBy)
}

func (cs *ChatSessionService) endSession(ctx context.Context, session *models.ChatSession, causerID *models.UserID, endedBy string) error {
	now := time.Now()
	session.Status = models.ChatStatusEnded
	session.EndedAt = &now

	if err := cs.store.UpdateChatSession(ctx, session); err != nil {
		return fmt.Errorf("ending chat session: %w", err)
	}

	t, err := cs.store.GetTicket(ctx, session.TicketID)
	if err == nil && t != nil {
		t.ChatEndedAt = &now
		t.Status = models.StatusOpen
		t.ResolvedAt, t.ClosedAt = nil, nil

		chatMeta := map[string]any{}
		if len(t.ChatMetadata) > 0 {
			_ = json.Unmarshal(t.ChatMetadata, &chatMeta)
		}
		chatMeta["ended_at"] = now.Format(time.RFC3339)
		if causerID != nil {
			chatMeta["ended_by"] = *causerID
		}
		if session.AgentJoinedAt != nil {
			chatMeta["duration_seconds"] = int(now.Sub(*session.AgentJoinedAt).Seconds())
		}
		t.ChatMetadata, _ = json.Marshal(chatMeta)
		_ = cs.store.UpdateTicket(ctx, t)
	}
	cs.announce(ctx, "chat.ended", session, t, map[string]any{"ended_by": endedBy})

	if cs.broadcaster != nil {
		_, _ = cs.broadcaster.Publish(TicketChannel(session.TicketID), "chat.session_ended", map[string]any{
			"session_id": session.ID,
			"ticket_id":  session.TicketID,
			"ended_by":   causerID,
		})
	}

	return nil
}

// CloseIdleSessions ends sessions that have had no activity for the given threshold.
func (cs *ChatSessionService) CloseIdleSessions(ctx context.Context, idleMinutes int) (int, error) {
	threshold := time.Now().Add(-time.Duration(idleMinutes) * time.Minute)
	sessions, err := cs.store.ListChatSessions(ctx, models.ChatSessionFilters{Active: true})
	if err != nil {
		return 0, err
	}

	count := 0
	for _, s := range sessions {
		if s.LastActivityAt != nil && s.LastActivityAt.Before(threshold) {
			if err := cs.endSession(ctx, s, nil, "system"); err == nil {
				count++
			}
		}
	}
	return count, nil
}

// MarkAbandonedSessions marks sessions that have been waiting too long without an agent.
func (cs *ChatSessionService) MarkAbandonedSessions(ctx context.Context, waitMinutes int) (int, error) {
	threshold := time.Now().Add(-time.Duration(waitMinutes) * time.Minute)
	waiting := models.ChatStatusWaiting
	sessions, err := cs.store.ListChatSessions(ctx, models.ChatSessionFilters{Status: &waiting})
	if err != nil {
		return 0, err
	}

	count := 0
	for _, s := range sessions {
		if s.CreatedAt.Before(threshold) {
			now := time.Now()
			s.Status = models.ChatStatusAbandoned
			s.EndedAt = &now
			_ = cs.store.UpdateChatSession(ctx, s)

			t, _ := cs.store.GetTicket(ctx, s.TicketID)
			if t != nil {
				t.Status = models.StatusOpen
				t.ResolvedAt, t.ClosedAt = nil, nil
				t.ChatEndedAt = &now
				_ = cs.store.UpdateTicket(ctx, t)
			}

			if cs.broadcaster != nil {
				_, _ = cs.broadcaster.Publish(TicketChannel(s.TicketID), "chat.session_abandoned", map[string]any{
					"session_id": s.ID,
				})
			}
			count++
		}
	}
	return count, nil
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ErrChatAlreadyRated is returned by RateChat for a chat that has a rating.
var ErrChatAlreadyRated = errors.New("this chat has already been rated")

// Typing broadcasts a typing indicator on the chat's ticket channel. It
// stores nothing; without a broadcaster it is a no-op.
func (cs *ChatSessionService) Typing(_ context.Context, session *models.ChatSession, isAgent bool) {
	if cs.broadcaster == nil {
		return
	}
	_, _ = cs.broadcaster.Publish(TicketChannel(session.TicketID), "chat.typing", map[string]any{
		"session_id": session.ID,
		"is_agent":   isAgent,
	})
}

// RateChat records the visitor's 1-5 rating (and optional comment) of an
// ended chat on the chat ticket's metadata, under "chat_rating"
// ({rating, comment, rated_at}). Ticket metadata is used because the stores
// persist it; a chat is rated once.
func (cs *ChatSessionService) RateChat(ctx context.Context, session *models.ChatSession, rating int, comment string) error {
	t, err := cs.store.GetTicket(ctx, session.TicketID)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("chat ticket %d not found", session.TicketID)
	}

	meta := map[string]any{}
	if len(t.Metadata) > 0 {
		_ = json.Unmarshal(t.Metadata, &meta)
	}
	if _, rated := meta["chat_rating"]; rated {
		return ErrChatAlreadyRated
	}
	entry := map[string]any{"rating": rating, "rated_at": time.Now().Format(time.RFC3339)}
	if comment != "" {
		entry["comment"] = comment
	}
	meta["chat_rating"] = entry
	t.Metadata, err = json.Marshal(meta)
	if err != nil {
		return err
	}
	return cs.store.UpdateTicket(ctx, t)
}

// announce sends a chat event to webhooks and workflows through Tickets. The
// payload is {"chat": {session_id, ticket_id, status, agent_id,
// department_id, ...extra}}: it never carries the visitor's chat token, the
// visitor's email or a message body. t may be nil; it is then loaded.
func (cs *ChatSessionService) announce(ctx context.Context, event string, session *models.ChatSession, t *models.Ticket, extra map[string]any) {
	if cs.Tickets == nil || session == nil {
		return
	}
	if t == nil {
		loaded, err := cs.store.GetTicket(ctx, session.TicketID)
		if err != nil || loaded == nil {
			return
		}
		t = loaded
	}
	var agentID any
	if session.AgentID != nil {
		agentID = *session.AgentID
	}
	var departmentID any
	if t.DepartmentID != nil {
		departmentID = *t.DepartmentID
	}
	chat := map[string]any{
		"session_id":    session.ID,
		"ticket_id":     session.TicketID,
		"status":        session.StatusString(),
		"agent_id":      agentID,
		"department_id": departmentID,
	}
	for k, v := range extra {
		chat[k] = v
	}
	cs.Tickets.emit(ctx, event, map[string]any{"chat": chat}, t)
}
