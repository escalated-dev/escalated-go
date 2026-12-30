package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/escalated-dev/escalated-go/ticketaccess"

	"github.com/escalated-dev/escalated-go/models"
)

// --- Chat Sessions ---

func (s *SQLiteStore) CreateChatSession(ctx context.Context, cs *models.ChatSession) error {
	q := fmt.Sprintf(`INSERT INTO %s (ticket_id, status, agent_id, visitor_user_agent, visitor_ip, visitor_page_url, agent_joined_at, last_activity_at, ended_at, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, s.t("chat_sessions"))
	cs.CreatedAt = time.Now()
	res, err := ticketaccess.ExecContext(ctx, s.db, q,
		cs.TicketID, cs.Status, cs.AgentID, cs.VisitorUserAgent, cs.VisitorIP, cs.VisitorPageURL,
		cs.AgentJoinedAt, cs.LastActivityAt, cs.EndedAt, cs.CreatedAt,
	)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	cs.ID = id
	return nil
}

func (s *SQLiteStore) GetChatSession(ctx context.Context, id int64) (*models.ChatSession, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, status, agent_id, visitor_user_agent, visitor_ip, visitor_page_url, agent_joined_at, last_activity_at, ended_at, created_at FROM %s WHERE id = ?`, s.t("chat_sessions"))
	cs := &models.ChatSession{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, id).Scan(
		&cs.ID, &cs.TicketID, &cs.Status, &cs.AgentID, &cs.VisitorUserAgent, &cs.VisitorIP, &cs.VisitorPageURL,
		&cs.AgentJoinedAt, &cs.LastActivityAt, &cs.EndedAt, &cs.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return cs, err
}

func (s *SQLiteStore) GetChatSessionByTicket(ctx context.Context, ticketID int64) (*models.ChatSession, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, status, agent_id, visitor_user_agent, visitor_ip, visitor_page_url, agent_joined_at, last_activity_at, ended_at, created_at FROM %s WHERE ticket_id = ? ORDER BY created_at DESC LIMIT 1`, s.t("chat_sessions"))
	cs := &models.ChatSession{}
	err := ticketaccess.QueryRowContext(ctx, s.db, q, ticketID).Scan(
		&cs.ID, &cs.TicketID, &cs.Status, &cs.AgentID, &cs.VisitorUserAgent, &cs.VisitorIP, &cs.VisitorPageURL,
		&cs.AgentJoinedAt, &cs.LastActivityAt, &cs.EndedAt, &cs.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return cs, err
}

func (s *SQLiteStore) UpdateChatSession(ctx context.Context, cs *models.ChatSession) error {
	stmt := s.chatSessionUpdate(cs)
	_, err := ticketaccess.ExecContext(ctx, s.db, stmt.Query, stmt.Args...)
	return err
}

// UpdateChatSessionAndTicket saves both or, on an error, neither. One that is
// gone or out of the user's sight by now is an error (sql.ErrNoRows).
func (s *SQLiteStore) UpdateChatSessionAndTicket(ctx context.Context, cs *models.ChatSession, t *models.Ticket) error {
	session, ticket := s.chatSessionUpdate(cs), s.ticketUpdate(t)
	session.Required, ticket.Required = true, true
	return ticketaccess.ExecTx(ctx, s.db, session, ticket)
}

// chatSessionUpdate is the statement of UpdateChatSession.
func (s *SQLiteStore) chatSessionUpdate(cs *models.ChatSession) ticketaccess.Statement {
	q := fmt.Sprintf(`UPDATE %s SET status=?, agent_id=?, agent_joined_at=?, last_activity_at=?, ended_at=? WHERE id=?`, s.t("chat_sessions"))
	return ticketaccess.Statement{Query: q, Args: []any{cs.Status, cs.AgentID, cs.AgentJoinedAt, cs.LastActivityAt, cs.EndedAt, cs.ID}}
}

func (s *SQLiteStore) ListChatSessions(ctx context.Context, f models.ChatSessionFilters) ([]*models.ChatSession, error) {
	var where []string
	var args []any

	if f.Active {
		where = append(where, "status IN (?, ?)")
		args = append(args, models.ChatStatusWaiting, models.ChatStatusActive)
	}
	if f.Status != nil {
		where = append(where, "status = ?")
		args = append(args, *f.Status)
	}
	if f.AgentID != nil {
		where = append(where, "agent_id = ?")
		args = append(args, *f.AgentID)
	}

	q := fmt.Sprintf(`SELECT id, ticket_id, status, agent_id, visitor_user_agent, visitor_ip, visitor_page_url, agent_joined_at, last_activity_at, ended_at, created_at FROM %s`, s.t("chat_sessions"))
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at ASC"

	rows, err := ticketaccess.QueryContext(ctx, s.db, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*models.ChatSession
	for rows.Next() {
		cs := &models.ChatSession{}
		if err := rows.Scan(&cs.ID, &cs.TicketID, &cs.Status, &cs.AgentID, &cs.VisitorUserAgent, &cs.VisitorIP, &cs.VisitorPageURL, &cs.AgentJoinedAt, &cs.LastActivityAt, &cs.EndedAt, &cs.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, cs)
	}
	return result, rows.Err()
}

// --- Chat Messages ---

func (s *SQLiteStore) CreateChatMessage(ctx context.Context, m *models.ChatMessage) error {
	q := fmt.Sprintf(`INSERT INTO %s (chat_session_id, sender_type, sender_id, body, created_at) VALUES (?,?,?,?,?)`, s.t("chat_messages"))
	m.CreatedAt = time.Now()
	res, err := ticketaccess.ExecContext(ctx, s.db, q, m.ChatSessionID, m.SenderType, m.SenderID, m.Body, m.CreatedAt)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	m.ID = id
	return nil
}

func (s *SQLiteStore) ListChatMessages(ctx context.Context, chatSessionID int64) ([]models.ChatMessage, error) {
	q := fmt.Sprintf(`SELECT id, chat_session_id, sender_type, sender_id, body, created_at FROM %s WHERE chat_session_id = ? ORDER BY created_at ASC`, s.t("chat_messages"))
	rows, err := ticketaccess.QueryContext(ctx, s.db, q, chatSessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []models.ChatMessage
	for rows.Next() {
		var m models.ChatMessage
		if err := rows.Scan(&m.ID, &m.ChatSessionID, &m.SenderType, &m.SenderID, &m.Body, &m.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

// --- Ticket Counts / Relations ---

func (s *SQLiteStore) CountTicketsByRequester(ctx context.Context, requesterType string, requesterID models.UserID) (int, error) {
	q := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE requester_type = ? AND requester_id = ?`, s.t("tickets"))
	var count int
	err := ticketaccess.QueryRowContext(ctx, s.db, q, requesterType, requesterID).Scan(&count)
	return count, err
}

func (s *SQLiteStore) ListRelatedTickets(ctx context.Context, ticketID int64) ([]models.RelatedTicket, error) {
	q := fmt.Sprintf(`SELECT id, reference, subject, status FROM %s WHERE (merged_into_id = ? OR split_from_id = ? OR id = (SELECT merged_into_id FROM %s WHERE id = ?) OR id = (SELECT split_from_id FROM %s WHERE id = ?)) AND id != ?`, s.t("tickets"), s.t("tickets"), s.t("tickets"))
	rows, err := ticketaccess.QueryContext(ctx, s.db, q, ticketID, ticketID, ticketID, ticketID, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []models.RelatedTicket
	for rows.Next() {
		var rt models.RelatedTicket
		if err := rows.Scan(&rt.ID, &rt.Reference, &rt.Subject, &rt.Status); err != nil {
			return nil, err
		}
		result = append(result, rt)
	}
	return result, rows.Err()
}

// --- Chat Routing Rules ---

func (s *SQLiteStore) CreateChatRoutingRule(ctx context.Context, r *models.ChatRoutingRule) error {
	q := fmt.Sprintf(`INSERT INTO %s (name, strategy, department_id, agent_ids, priority, max_concurrent_chats, is_active, created_at) VALUES (?,?,?,?,?,?,?,?)`, s.t("chat_routing_rules"))
	r.CreatedAt = time.Now()
	res, err := ticketaccess.ExecContext(ctx, s.db, q,
		r.Name, r.Strategy, r.DepartmentID, encodeChatRuleAgentIDs(r.AgentIDs), r.Priority, r.MaxConcurrentChats, r.IsActive, r.CreatedAt,
	)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	r.ID = id
	return nil
}

func (s *SQLiteStore) GetChatRoutingRule(ctx context.Context, id int64) (*models.ChatRoutingRule, error) {
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE id = ?`, chatRuleColumns, s.t("chat_routing_rules"))
	r, err := scanChatRule(ticketaccess.QueryRowContext(ctx, s.db, q, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// ListActiveChatRoutingRules returns the active rules, highest priority first.
// With a department it returns that department's rules followed by the global
// (no-department) ones; with nil it returns every active rule.
func (s *SQLiteStore) ListActiveChatRoutingRules(ctx context.Context, departmentID *int64) ([]*models.ChatRoutingRule, error) {
	where, args := `is_active = 1`, []any{}
	if departmentID != nil {
		where, args = `is_active = 1 AND (department_id = ? OR department_id IS NULL)`, []any{*departmentID}
	}
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE %s %s`, chatRuleColumns, s.t("chat_routing_rules"), where, chatRuleOrder)
	rows, err := ticketaccess.QueryContext(ctx, s.db, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*models.ChatRoutingRule
	for rows.Next() {
		r, err := scanChatRule(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *SQLiteStore) UpdateChatRoutingRule(ctx context.Context, r *models.ChatRoutingRule) error {
	q := fmt.Sprintf(`UPDATE %s SET name=?, strategy=?, department_id=?, agent_ids=?, priority=?, max_concurrent_chats=?, is_active=? WHERE id=?`, s.t("chat_routing_rules"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, r.Name, r.Strategy, r.DepartmentID, encodeChatRuleAgentIDs(r.AgentIDs), r.Priority, r.MaxConcurrentChats, r.IsActive, r.ID)
	return err
}

func (s *SQLiteStore) DeleteChatRoutingRule(ctx context.Context, id int64) error {
	q := fmt.Sprintf(`DELETE FROM %s WHERE id = ?`, s.t("chat_routing_rules"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

func (s *SQLiteStore) CountActiveChatsForAgent(ctx context.Context, agentID models.UserID) (int, error) {
	q := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE agent_id = ? AND status = ?`, s.t("chat_sessions"))
	var count int
	err := ticketaccess.QueryRowContext(ctx, s.db, q, agentID, models.ChatStatusActive).Scan(&count)
	return count, err
}
