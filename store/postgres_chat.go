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

func (s *PostgresStore) CreateChatSession(ctx context.Context, cs *models.ChatSession) error {
	q := fmt.Sprintf(`INSERT INTO %s (ticket_id, status, agent_id, visitor_user_agent, visitor_ip, visitor_page_url, agent_joined_at, last_activity_at, ended_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`, s.t("chat_sessions"))
	cs.CreatedAt = time.Now()
	return ticketaccess.QueryRowContext(ctx, s.db, q,
		cs.TicketID, cs.Status, cs.AgentID, cs.VisitorUserAgent, cs.VisitorIP, cs.VisitorPageURL,
		cs.AgentJoinedAt, cs.LastActivityAt, cs.EndedAt, cs.CreatedAt,
	).Scan(&cs.ID)
}

func (s *PostgresStore) GetChatSession(ctx context.Context, id int64) (*models.ChatSession, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, status, agent_id, visitor_user_agent, visitor_ip, visitor_page_url, agent_joined_at, last_activity_at, ended_at, created_at FROM %s WHERE id = $1`, s.t("chat_sessions"))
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

func (s *PostgresStore) GetChatSessionByTicket(ctx context.Context, ticketID int64) (*models.ChatSession, error) {
	q := fmt.Sprintf(`SELECT id, ticket_id, status, agent_id, visitor_user_agent, visitor_ip, visitor_page_url, agent_joined_at, last_activity_at, ended_at, created_at FROM %s WHERE ticket_id = $1 ORDER BY created_at DESC LIMIT 1`, s.t("chat_sessions"))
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

func (s *PostgresStore) UpdateChatSession(ctx context.Context, cs *models.ChatSession) error {
	stmt := s.chatSessionUpdate(cs)
	_, err := ticketaccess.ExecContext(ctx, s.db, stmt.Query, stmt.Args...)
	return err
}

// UpdateChatSessionAndTicket saves both or, on an error, neither. One that is
// gone or out of the user's sight by now is an error (sql.ErrNoRows).
func (s *PostgresStore) UpdateChatSessionAndTicket(ctx context.Context, cs *models.ChatSession, t *models.Ticket) error {
	session, ticket := s.chatSessionUpdate(cs), s.ticketUpdate(t)
	session.Required, ticket.Required = true, true
	return ticketaccess.ExecTx(ctx, s.db, session, ticket)
}

// chatSessionUpdate is the statement of UpdateChatSession.
func (s *PostgresStore) chatSessionUpdate(cs *models.ChatSession) ticketaccess.Statement {
	q := fmt.Sprintf(`UPDATE %s SET status=$1, agent_id=$2, agent_joined_at=$3, last_activity_at=$4, ended_at=$5 WHERE id=$6`, s.t("chat_sessions"))
	return ticketaccess.Statement{Query: q, Args: []any{cs.Status, cs.AgentID, cs.AgentJoinedAt, cs.LastActivityAt, cs.EndedAt, cs.ID}}
}

func (s *PostgresStore) ListChatSessions(ctx context.Context, f models.ChatSessionFilters) ([]*models.ChatSession, error) {
	var where []string
	var args []any
	idx := 1

	if f.Active {
		where = append(where, fmt.Sprintf("status IN ($%d, $%d)", idx, idx+1))
		args = append(args, models.ChatStatusWaiting, models.ChatStatusActive)
		idx += 2
	}
	if f.Status != nil {
		where = append(where, fmt.Sprintf("status = $%d", idx))
		args = append(args, *f.Status)
		idx++
	}
	if f.AgentID != nil {
		where = append(where, fmt.Sprintf("agent_id = $%d", idx))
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

func (s *PostgresStore) CreateChatMessage(ctx context.Context, m *models.ChatMessage) error {
	q := fmt.Sprintf(`INSERT INTO %s (chat_session_id, sender_type, sender_id, body, created_at) VALUES ($1,$2,$3,$4,$5) RETURNING id`, s.t("chat_messages"))
	m.CreatedAt = time.Now()
	return ticketaccess.QueryRowContext(ctx, s.db, q, m.ChatSessionID, m.SenderType, m.SenderID, m.Body, m.CreatedAt).Scan(&m.ID)
}

func (s *PostgresStore) ListChatMessages(ctx context.Context, chatSessionID int64) ([]models.ChatMessage, error) {
	q := fmt.Sprintf(`SELECT id, chat_session_id, sender_type, sender_id, body, created_at FROM %s WHERE chat_session_id = $1 ORDER BY created_at ASC`, s.t("chat_messages"))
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

func (s *PostgresStore) CountTicketsByRequester(ctx context.Context, requesterType string, requesterID models.UserID) (int, error) {
	q := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE requester_type = $1 AND requester_id = $2`, s.t("tickets"))
	var count int
	err := ticketaccess.QueryRowContext(ctx, s.db, q, requesterType, requesterID).Scan(&count)
	return count, err
}

func (s *PostgresStore) ListRelatedTickets(ctx context.Context, ticketID int64) ([]models.RelatedTicket, error) {
	q := fmt.Sprintf(`SELECT id, reference, subject, status FROM %s WHERE (merged_into_id = $1 OR split_from_id = $2 OR id = (SELECT merged_into_id FROM %s WHERE id = $3) OR id = (SELECT split_from_id FROM %s WHERE id = $4)) AND id != $5`, s.t("tickets"), s.t("tickets"), s.t("tickets"))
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

func (s *PostgresStore) CreateChatRoutingRule(ctx context.Context, r *models.ChatRoutingRule) error {
	q := fmt.Sprintf(`INSERT INTO %s (name, strategy, department_id, agent_ids, priority, max_concurrent_chats, is_active, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, s.t("chat_routing_rules"))
	r.CreatedAt = time.Now()
	return ticketaccess.QueryRowContext(ctx, s.db, q,
		r.Name, r.Strategy, r.DepartmentID, encodeChatRuleAgentIDs(r.AgentIDs), r.Priority, r.MaxConcurrentChats, r.IsActive, r.CreatedAt,
	).Scan(&r.ID)
}

func (s *PostgresStore) GetChatRoutingRule(ctx context.Context, id int64) (*models.ChatRoutingRule, error) {
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE id = $1`, chatRuleColumns, s.t("chat_routing_rules"))
	r, err := scanChatRule(ticketaccess.QueryRowContext(ctx, s.db, q, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// ListActiveChatRoutingRules returns the active rules, highest priority first.
// With a department it returns that department's rules followed by the global
// (no-department) ones; with nil it returns every active rule.
func (s *PostgresStore) ListActiveChatRoutingRules(ctx context.Context, departmentID *int64) ([]*models.ChatRoutingRule, error) {
	where, args := `is_active = true`, []any{}
	if departmentID != nil {
		where, args = `is_active = true AND (department_id = $1 OR department_id IS NULL)`, []any{*departmentID}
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

func (s *PostgresStore) UpdateChatRoutingRule(ctx context.Context, r *models.ChatRoutingRule) error {
	q := fmt.Sprintf(`UPDATE %s SET name=$1, strategy=$2, department_id=$3, agent_ids=$4, priority=$5, max_concurrent_chats=$6, is_active=$7 WHERE id=$8`, s.t("chat_routing_rules"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, r.Name, r.Strategy, r.DepartmentID, encodeChatRuleAgentIDs(r.AgentIDs), r.Priority, r.MaxConcurrentChats, r.IsActive, r.ID)
	return err
}

func (s *PostgresStore) DeleteChatRoutingRule(ctx context.Context, id int64) error {
	q := fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, s.t("chat_routing_rules"))
	_, err := ticketaccess.ExecContext(ctx, s.db, q, id)
	return err
}

func (s *PostgresStore) CountActiveChatsForAgent(ctx context.Context, agentID models.UserID) (int, error) {
	q := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE agent_id = $1 AND status = $2`, s.t("chat_sessions"))
	var count int
	err := ticketaccess.QueryRowContext(ctx, s.db, q, agentID, models.ChatStatusActive).Scan(&count)
	return count, err
}
