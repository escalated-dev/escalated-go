package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/escalated-dev/escalated-go/ticketaccess"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
)

// macroToInt and macroToString are helpers identical in shape to
// automation_runner.go's toInt/toString. They are duplicated under
// distinct names so the two services compile independently when their
// feature branches land separately. Once both have merged, the helpers
// can be deduplicated into a shared file.
func macroToInt(v interface{}) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		var n int
		_, _ = fmt.Sscanf(x, "%d", &n)
		return n
	}
	return 0
}

func macroToString(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// MacroService manages and applies agent macros.
//
// Distinct from Workflow (admin event-driven) and Automation (admin
// time-based). See escalated-developer-context/domain-model/
// workflows-automations-macros.md.
type MacroService struct {
	Access *ticketaccess.Access
	DB     *sql.DB
	Logger *log.Logger

	// Tickets, when set, carries status, priority, assignment and department
	// actions through the ticket service, so they record activity and fire
	// webhooks and workflows (Laravel routes these through TicketService).
	// The routers set it; when nil the actions write the row directly.
	Tickets *TicketService
}

// NewMacroService constructs a service with the given DB and a logger
// (a default logger is used if nil).
func NewMacroService(db *sql.DB, logger *log.Logger, access ...*ticketaccess.Access) *MacroService {
	if logger == nil {
		logger = log.Default()
	}
	var policy *ticketaccess.Access
	if len(access) > 0 {
		policy = access[0]
	}
	return &MacroService{DB: db, Logger: logger, Access: policy}
}

// ListForAgent returns macros visible to the given agent: shared macros
// plus macros they created themselves.
func (s *MacroService) ListForAgent(agentID models.UserID) ([]models.Macro, error) {
	rows, err := s.DB.Query(
		s.query(`SELECT id, name, description, actions, is_shared, created_by, created_at, updated_at
		   FROM escalated_macros
		  WHERE is_shared = TRUE OR created_by = ?
		  ORDER BY name ASC`),
		agentID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var macros []models.Macro
	for rows.Next() {
		var m models.Macro
		var createdBy sql.NullString
		if err := rows.Scan(
			&m.ID, &m.Name, &m.Description, &m.Actions, &m.IsShared,
			&createdBy, &m.CreatedAt, &m.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if createdBy.Valid {
			uid := models.UserID(createdBy.String)
			m.CreatedBy = &uid
		}
		macros = append(macros, m)
	}
	return macros, rows.Err()
}

// FindByID returns the macro with the given id or sql.ErrNoRows.
func (s *MacroService) FindByID(id int64) (*models.Macro, error) {
	var m models.Macro
	var createdBy sql.NullString
	err := s.DB.QueryRow(
		s.query(`SELECT id, name, description, actions, is_shared, created_by, created_at, updated_at
		   FROM escalated_macros
		  WHERE id = ?`),
		id,
	).Scan(
		&m.ID, &m.Name, &m.Description, &m.Actions, &m.IsShared,
		&createdBy, &m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if createdBy.Valid {
		uid := models.UserID(createdBy.String)
		m.CreatedBy = &uid
	}
	return &m, nil
}

// Create inserts a new macro and returns it with its assigned ID.
func (s *MacroService) Create(m *models.Macro) error {
	now := time.Now()
	res, err := sqldialect.ExecInsert(s.DB, s.query(`INSERT INTO escalated_macros (name, description, actions, is_shared, created_by, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`),
		m.Name, m.Description, m.Actions, m.IsShared, m.CreatedBy, now, now,
	)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	m.ID = id
	m.CreatedAt = now
	m.UpdatedAt = now
	return nil
}

// Update saves changes to the given macro.
func (s *MacroService) Update(m *models.Macro) error {
	_, err := s.DB.Exec(
		s.query(`UPDATE escalated_macros
		    SET name = ?, description = ?, actions = ?, is_shared = ?, updated_at = ?
		  WHERE id = ?`),
		m.Name, m.Description, m.Actions, m.IsShared, time.Now(), m.ID,
	)
	return err
}

// Delete removes the macro with the given id.
func (s *MacroService) Delete(id int64) error {
	_, err := s.DB.Exec(s.query(`DELETE FROM escalated_macros WHERE id = ?`), id)
	return err
}

// Apply executes each action in the macro against the given ticket id,
// authored by the given agent. Per-action failures are logged and do
// not abort the rest of the bundle.
func (s *MacroService) Apply(macro *models.Macro, ticketID int64, agentID models.UserID) error {
	return s.ApplyContext(context.Background(), macro, ticketID, agentID)
}
func (s *MacroService) ApplyContext(ctx context.Context, macro *models.Macro, ticketID int64, agentID models.UserID) error {
	var found int
	if err := ticketaccess.QueryRowContext(ctx, s.DB, s.query("SELECT 1 FROM escalated_tickets WHERE id=?"), ticketID).Scan(&found); err != nil {
		return err
	}

	var actions []models.MacroAction
	if len(macro.Actions) > 0 {
		if err := json.Unmarshal(macro.Actions, &actions); err != nil {
			return fmt.Errorf("parse actions: %w", err)
		}
	}

	for _, action := range actions {
		if err := s.runActionContext(ctx, action, ticketID, agentID); err != nil {
			s.Logger.Printf("macro #%d action %s on ticket #%d (agent %s) failed: %v",
				macro.ID, action.Type, ticketID, agentID, err)
		}
	}
	return nil
}

func (s *MacroService) runAction(action models.MacroAction, ticketID int64, agentID models.UserID) error {
	return s.runActionContext(context.Background(), action, ticketID, agentID)
}
func (s *MacroService) runActionContext(ctx context.Context, action models.MacroAction, ticketID int64, agentID models.UserID) error {
	if handled, err := s.runViaTicketService(ctx, action, ticketID, agentID); handled {
		return err
	}
	switch action.Type {
	case "change_status", "set_status":
		status, custom, err := resolveStatusDirect(ctx, s.DB, s.query, action.Value)
		if err != nil {
			return err
		}
		_, err = ticketaccess.ExecContext(ctx, s.DB,
			s.query(`UPDATE escalated_tickets SET status = ?, ticket_status_id = ?, updated_at = ?`+reopenClause(status)+` WHERE id = ?`),
			status, custom, time.Now(), ticketID,
		)
		return err
	case "change_priority", "set_priority":
		_, err := ticketaccess.ExecContext(ctx, s.DB,
			s.query(`UPDATE escalated_tickets SET priority = ?, updated_at = ? WHERE id = ?`),
			macroToInt(action.Value), time.Now(), ticketID,
		)
		return err
	case "assign":
		if s.Access != nil && !s.Access.CanViewUser(ctx, models.UserID(macroToString(action.Value)), ticketID, true) {
			return fmt.Errorf("agent cannot access ticket")
		}
		_, err := ticketaccess.ExecContext(ctx, s.DB,
			s.query(`UPDATE escalated_tickets SET assigned_to = ?, updated_at = ? WHERE id = ?`),
			models.UserID(macroToString(action.Value)), time.Now(), ticketID,
		)
		return err
	case "add_tag":
		var tagID int64
		err := ticketaccess.QueryRowContext(ctx, s.DB,
			s.query(`SELECT id FROM escalated_tags WHERE name = ?`),
			macroToString(action.Value),
		).Scan(&tagID)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if s.Tickets != nil {
			var causer *models.UserID
			if !agentID.Empty() {
				causer = &agentID
			}
			return s.Tickets.AddTag(ctx, ticketID, tagID, causer)
		}
		_, err = ticketaccess.ExecContext(ctx, s.DB,
			s.query(`INSERT INTO escalated_ticket_tags (ticket_id, tag_id) VALUES (?, ?) ON CONFLICT DO NOTHING`),
			ticketID, tagID,
		)
		return err
	case "add_reply":
		_, err := ticketaccess.ExecContext(ctx, s.DB,
			s.query(`INSERT INTO escalated_replies (ticket_id, author_id, body, is_internal, created_at, updated_at)
			 VALUES (?, ?, ?, FALSE, ?, ?)`),
			ticketID, agentID, macroToString(action.Value), time.Now(), time.Now(),
		)
		return err
	case "add_note":
		_, err := ticketaccess.ExecContext(ctx, s.DB,
			s.query(`INSERT INTO escalated_replies (ticket_id, author_id, body, is_internal, created_at, updated_at)
			 VALUES (?, ?, ?, TRUE, ?, ?)`),
			ticketID, agentID, macroToString(action.Value), time.Now(), time.Now(),
		)
		return err
	case "insert_canned_reply":
		// Frontend resolves the canned response template before POSTing;
		// stored value is the resolved text body.
		_, err := ticketaccess.ExecContext(ctx, s.DB,
			s.query(`INSERT INTO escalated_replies (ticket_id, author_id, body, is_internal, created_at, updated_at)
			 VALUES (?, ?, ?, FALSE, ?, ?)`),
			ticketID, agentID, macroToString(action.Value), time.Now(), time.Now(),
		)
		return err
	}
	// Unknown action type — skip silently for forward-compat.
	return nil
}

// lookupID reads an id, or finds the row of table named v; 0 when there is
// none.
func (s *MacroService) lookupID(ctx context.Context, table string, v interface{}) (int64, error) {
	if id := macroToInt(v); id > 0 {
		return int64(id), nil
	}
	name := strings.TrimSpace(macroToString(v))
	if name == "" {
		return 0, nil
	}
	var id int64
	err := ticketaccess.QueryRowContext(ctx, s.DB, s.query(`SELECT id FROM `+table+` WHERE name = ?`), name).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}

func (s *MacroService) query(query string) string {
	if s.Access != nil {
		query = strings.ReplaceAll(query, "escalated_", s.Access.Prefix)
	}
	return sqldialect.Rebind(s.DB, query)
}

// runViaTicketService runs the actions the ticket service owns. handled is
// false when there is no service or the action is not one of them.
func (s *MacroService) runViaTicketService(ctx context.Context, action models.MacroAction, ticketID int64, agentID models.UserID) (handled bool, err error) {
	if s.Tickets == nil {
		return false, nil
	}
	var causer *models.UserID
	if !agentID.Empty() {
		causer = &agentID
	}
	switch action.Type {
	case "change_status", "set_status", "status":
		// A built-in status or a custom status's slug.
		return true, s.Tickets.ChangeStatusValue(ctx, ticketID, action.Value, causer)
	case "change_priority", "set_priority", "priority":
		priority, ok := PriorityFromValue(action.Value)
		if !ok {
			return true, ErrInvalidPriority
		}
		return true, s.Tickets.ChangePriority(ctx, ticketID, priority, causer)
	case "reply", "note":
		// The shared macro editor's names (Laravel MacroService): a public
		// reply or an internal note by the agent.
		authorType := "User"
		_, err := s.Tickets.AddReply(ctx, ticketID, macroToString(action.Value), &authorType, causer, action.Type == "note")
		return true, err
	case "tags":
		// Tags by id or name: a list, or the editor's comma-separated text.
		values, ok := action.Value.([]interface{})
		if !ok {
			values = nil
			for _, part := range strings.Split(macroToString(action.Value), ",") {
				values = append(values, strings.TrimSpace(part))
			}
		}
		for _, v := range values {
			id, err := s.lookupID(ctx, "escalated_tags", v)
			if err != nil {
				return true, err
			}
			if id > 0 {
				if err := s.Tickets.AddTag(ctx, ticketID, id, causer); err != nil {
					return true, err
				}
			}
		}
		return true, nil
	case "assign":
		return true, s.Tickets.Assign(ctx, ticketID, models.UserID(macroToString(action.Value)), causer)
	case "set_department", "change_department", "department":
		// A department id, or its name as the editor allows.
		id, err := s.lookupID(ctx, "escalated_departments", action.Value)
		if err != nil {
			return true, err
		}
		if id == 0 {
			return true, ErrInvalidDepartment
		}
		return true, s.Tickets.ChangeDepartment(ctx, ticketID, id, causer)
	}
	return false, nil
}
