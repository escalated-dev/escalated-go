// Package services contains business-logic services for the Escalated Go port.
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

// AutomationRunner is the time-based admin rules engine. It scans open
// tickets against active Automation rows and applies matched actions.
//
// Distinct from the event-driven Workflow engine and the agent-manual
// Macro feature. See escalated-developer-context/domain-model/
// workflows-automations-macros.md.
//
// Schedule by calling Run() from a host-app cron / scheduler — every
// 5 minutes is the portfolio convention.
type AutomationRunner struct {
	Access *ticketaccess.Access
	DB     *sql.DB
	Logger *log.Logger
	// Tickets, when set, carries add_tag through the ticket service so it
	// records activity and announces ticket.tag_added.
	Tickets *TicketService
}

// NewAutomationRunner constructs a runner with the given DB and a logger
// (a default logger is used if nil).
func NewAutomationRunner(db *sql.DB, logger *log.Logger, access ...*ticketaccess.Access) *AutomationRunner {
	if logger == nil {
		logger = log.Default()
	}
	var policy *ticketaccess.Access
	if len(access) > 0 {
		policy = access[0]
	}
	return &AutomationRunner{DB: db, Logger: logger, Access: policy}
}

// Run is RunContext with context.Background().
func (r *AutomationRunner) Run() (int, error) {
	return r.RunContext(context.Background())
}

// RunContext evaluates all active automations and applies actions to
// matching tickets. Returns the count of (automation × ticket) action
// applications. The actions (and what they fire through Tickets) run under
// ctx.
//
// Per-action and per-automation failures are logged and swallowed so a
// single bad rule does not abort the rest.
func (r *AutomationRunner) RunContext(ctx context.Context) (int, error) {
	rows, err := r.DB.Query(
		r.query(`SELECT id, name, description, conditions, actions, active, position, last_run_at
		   FROM escalated_automations
		  WHERE active = TRUE
		  ORDER BY position ASC, id ASC`),
	)
	if err != nil {
		return 0, fmt.Errorf("automation: list active: %w", err)
	}
	defer rows.Close()

	var automations []models.Automation
	for rows.Next() {
		var a models.Automation
		var lastRun sql.NullTime
		if err := rows.Scan(
			&a.ID, &a.Name, &a.Description, &a.Conditions, &a.Actions,
			&a.Active, &a.Position, &lastRun,
		); err != nil {
			return 0, fmt.Errorf("automation: scan: %w", err)
		}
		if lastRun.Valid {
			a.LastRunAt = &lastRun.Time
		}
		automations = append(automations, a)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("automation: rows: %w", err)
	}

	affected := 0
	for _, automation := range automations {
		n, err := r.runOne(ctx, automation)
		if err != nil {
			r.Logger.Printf("automation #%d (%s) failed: %v", automation.ID, automation.Name, err)
			continue
		}
		affected += n
	}

	return affected, nil
}

func (r *AutomationRunner) runOne(ctx context.Context, automation models.Automation) (int, error) {
	tickets, err := r.findMatchingTickets(automation)
	if err != nil {
		return 0, err
	}

	for _, ticket := range tickets {
		r.executeActions(ctx, automation, ticket)
	}

	if _, err := r.DB.Exec(
		r.query(`UPDATE escalated_automations SET last_run_at = ?, updated_at = ? WHERE id = ?`),
		time.Now(), time.Now(), automation.ID,
	); err != nil {
		return 0, fmt.Errorf("update last_run_at: %w", err)
	}

	return len(tickets), nil
}

func (r *AutomationRunner) findMatchingTickets(a models.Automation) ([]models.Ticket, error) {
	var conds []models.AutomationCondition
	if len(a.Conditions) > 0 {
		if err := json.Unmarshal(a.Conditions, &conds); err != nil {
			return nil, fmt.Errorf("parse conditions: %w", err)
		}
	}

	// Open ticket = not yet resolved or closed. Match Laravel's open()
	// scope semantics with timestamp checks.
	clauses := []string{"resolved_at IS NULL", "closed_at IS NULL"}
	args := []interface{}{}

	for _, c := range conds {
		switch c.Field {
		case "account":
			clause, bindings := accountClause(c.Value, c.Operator)
			clauses = append(clauses, clause)
			args = append(args, bindings...)
		case "department_id":
			clauses = append(clauses, "department_id = ?")
			args = append(args, toInt(c.Value))
		case "ticket_type":
			clauses = append(clauses, "ticket_type = ?")
			args = append(args, toString(c.Value))
		case "hours_since_created":
			threshold := hoursAgo(toInt(c.Value))
			clauses = append(clauses, fmt.Sprintf("created_at %s ?", flipOperator(c.Operator)))
			args = append(args, threshold)
		case "hours_since_updated":
			threshold := hoursAgo(toInt(c.Value))
			clauses = append(clauses, fmt.Sprintf("updated_at %s ?", flipOperator(c.Operator)))
			args = append(args, threshold)
		case "hours_since_assigned":
			threshold := hoursAgo(toInt(c.Value))
			clauses = append(clauses, "assigned_to IS NOT NULL")
			clauses = append(clauses, fmt.Sprintf("updated_at %s ?", flipOperator(c.Operator)))
			args = append(args, threshold)
		case "status":
			// The editor sends the slug; older rows may hold the number.
			status, ok := StatusFromValue(c.Value)
			if !ok {
				clauses = append(clauses, "1=0")
				continue
			}
			clauses = append(clauses, "status = ?")
			args = append(args, status)
		case "priority":
			priority, ok := PriorityFromValue(c.Value)
			if !ok {
				clauses = append(clauses, "1=0")
				continue
			}
			clauses = append(clauses, "priority = ?")
			args = append(args, priority)
		case "assigned":
			if s, _ := c.Value.(string); s == "unassigned" {
				clauses = append(clauses, "assigned_to IS NULL")
			} else if s == "assigned" {
				clauses = append(clauses, "assigned_to IS NOT NULL")
			}
		case "subject_contains":
			clauses = append(clauses, "subject LIKE ?")
			args = append(args, "%"+toString(c.Value)+"%")
			// Unknown fields skipped silently for forward-compat.
		}
	}

	q := fmt.Sprintf(
		`SELECT id, reference, subject, status, priority, assigned_to, resolved_at, closed_at, created_at, updated_at
		   FROM escalated_tickets
		  WHERE %s`,
		strings.Join(clauses, " AND "),
	)

	rows, err := r.DB.Query(r.query(q), args...)
	if err != nil {
		return nil, fmt.Errorf("query tickets: %w", err)
	}
	defer rows.Close()

	var tickets []models.Ticket
	for rows.Next() {
		var t models.Ticket
		var assignedTo sql.NullString
		var resolvedAt, closedAt sql.NullTime
		if err := rows.Scan(
			&t.ID, &t.Reference, &t.Subject, &t.Status, &t.Priority,
			&assignedTo, &resolvedAt, &closedAt, &t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan ticket: %w", err)
		}
		if assignedTo.Valid {
			uid := models.UserID(assignedTo.String)
			t.AssignedTo = &uid
		}
		if resolvedAt.Valid {
			t.ResolvedAt = &resolvedAt.Time
		}
		if closedAt.Valid {
			t.ClosedAt = &closedAt.Time
		}
		tickets = append(tickets, t)
	}
	return tickets, rows.Err()
}

func (r *AutomationRunner) executeActions(ctx context.Context, a models.Automation, t models.Ticket) {
	var actions []models.AutomationAction
	if len(a.Actions) > 0 {
		if err := json.Unmarshal(a.Actions, &actions); err != nil {
			r.Logger.Printf("automation #%d: parse actions: %v", a.ID, err)
			return
		}
	}

	for _, action := range actions {
		if err := r.runAction(ctx, a, t, action); err != nil {
			r.Logger.Printf("automation #%d action %s on ticket #%d failed: %v",
				a.ID, action.Type, t.ID, err)
		}
	}
}

func (r *AutomationRunner) runAction(ctx context.Context, a models.Automation, t models.Ticket, action models.AutomationAction) error {
	switch action.Type {
	case "change_status":
		// The editor sends the slug ("closed"); toInt made it 0 (open). A
		// custom status's slug sets its category's anchor and the custom
		// status; a built-in clears it.
		status, custom, err := resolveStatusDirect(ctx, r.DB, r.query, action.Value)
		if err != nil {
			return err
		}
		_, err = r.DB.Exec(
			r.query(`UPDATE escalated_tickets SET status = ?, ticket_status_id = ?, updated_at = ?`+reopenClause(status)+` WHERE id = ?`),
			status, custom, time.Now(), t.ID,
		)
		return err
	case "change_priority":
		priority, ok := PriorityFromValue(action.Value)
		if !ok {
			return ErrInvalidPriority
		}
		_, err := r.DB.Exec(
			r.query(`UPDATE escalated_tickets SET priority = ?, updated_at = ? WHERE id = ?`),
			priority, time.Now(), t.ID,
		)
		return err
	case "set_ticket_type":
		_, err := r.DB.Exec(
			r.query(`UPDATE escalated_tickets SET ticket_type = ?, updated_at = ? WHERE id = ?`),
			toString(action.Value), time.Now(), t.ID,
		)
		return err
	case "assign":
		if r.Access != nil && !r.Access.CanViewUser(ctx, models.UserID(toString(action.Value)), t.ID, true) {
			return fmt.Errorf("agent cannot access ticket")
		}
		_, err := r.DB.Exec(
			r.query(`UPDATE escalated_tickets SET assigned_to = ?, updated_at = ? WHERE id = ?`),
			models.UserID(toString(action.Value)), time.Now(), t.ID,
		)
		return err
	case "add_tag":
		// Find tag id by name; ignore unknown.
		var tagID int64
		err := r.DB.QueryRow(
			r.query(`SELECT id FROM escalated_tags WHERE name = ?`),
			toString(action.Value),
		).Scan(&tagID)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if r.Tickets != nil {
			return r.Tickets.AddTag(ctx, t.ID, tagID, nil)
		}
		// Idempotent insert into the join table.
		_, err = r.DB.Exec(
			r.query(`INSERT INTO escalated_ticket_tags (ticket_id, tag_id) VALUES (?, ?) ON CONFLICT DO NOTHING`),
			t.ID, tagID,
		)
		return err
	case "add_note":
		// Written the way the workflow runner writes its notes: internal, and
		// system-authored, since no agent wrote it.
		_, err := r.DB.Exec(
			r.query(`INSERT INTO escalated_replies (ticket_id, body, is_internal, is_system, created_at, updated_at)
			 VALUES (?, ?, TRUE, TRUE, ?, ?)`),
			t.ID, toString(action.Value), time.Now(), time.Now(),
		)
		return err
	case "add_follower":
		_, err := r.DB.Exec(r.query("INSERT INTO escalated_ticket_followers (ticket_id,user_id) VALUES (?,?) ON CONFLICT DO NOTHING"), t.ID, models.UserID(toString(action.Value)))
		return err
	}
	// Unknown action type — skip silently.
	return nil
}

// flipOperator: "hours_since > N" means timestamp < (now - N hours), so
// the SQL operator is the inverse of the user-facing operator.
func flipOperator(op string) string {
	switch op {
	case ">":
		return "<"
	case ">=":
		return "<="
	case "<":
		return ">"
	case "<=":
		return ">="
	case "=":
		return "="
	default:
		return "<"
	}
}

func hoursAgo(hours int) time.Time {
	return time.Now().Add(-time.Duration(hours) * time.Hour)
}

func toInt(v interface{}) int {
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

func toString(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func (r *AutomationRunner) query(query string) string {
	if r.Access != nil {
		query = strings.ReplaceAll(query, "escalated_", r.Access.Prefix)
	}
	return sqldialect.Rebind(r.DB, query)
}
