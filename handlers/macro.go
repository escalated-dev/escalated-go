package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/escalated-dev/escalated-go/ticketaccess"

	"github.com/go-chi/chi/v5"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

// MacroHandler exposes admin CRUD over Macro definitions and the
// agent-facing apply endpoint.
//
// Distinct from WorkflowHandler (admin event-driven) and
// AutomationHandler (admin time-based). See escalated-developer-context/
// domain-model/workflows-automations-macros.md.
//
// Today this handler talks to *sql.DB directly via MacroService. A
// follow-up will move CRUD onto a store.Store-style interface for parity
// with the rest of the admin/agent handlers.
type MacroHandler struct {
	DB      *sql.DB
	Service *services.MacroService

	// Pages serves Escalated/Admin/Macros/Index from GET /admin/macros and
	// answers the page's writes the Inertia way. Set by the router.
	Pages PageSupport

	// Permissions is a user's permissions while roles & permissions is on:
	// AgentApply needs the permission of every action. Nil while it is off.
	Permissions func(ctx context.Context, id models.UserID) ([]string, error)
}

// NewMacroHandler constructs the handler.
func NewMacroHandler(db *sql.DB, svc *services.MacroService) *MacroHandler {
	if svc == nil {
		svc = services.NewMacroService(db, nil)
	}
	return &MacroHandler{DB: db, Service: svc}
}

// AdminList handles GET /admin/macros — list all macros for admin, or the
// Escalated/Admin/Macros/Index page for a page visit.
func (h *MacroHandler) AdminList(w http.ResponseWriter, r *http.Request) {
	out, err := h.listAll(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if h.Pages.wantsPage(r) {
		h.renderIndex(w, r, out, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"macros": out})
}

func (h *MacroHandler) listAll(r *http.Request) ([]models.Macro, error) {
	rows, err := ticketaccess.QueryContext(r.Context(), h.DB, sqldialect.Rebind(h.DB, `SELECT id, name, description, actions, is_shared, created_by, created_at, updated_at
		   FROM escalated_macros
		  ORDER BY name ASC`),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []models.Macro{}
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
		out = append(out, m)
	}
	return out, rows.Err()
}

// renderIndex renders Escalated/Admin/Macros/Index (Laravel
// Admin\MacroController::index): each macro with its actions and creator.
func (h *MacroHandler) renderIndex(w http.ResponseWriter, r *http.Request, macros []models.Macro, errs map[string]string) {
	if macros == nil {
		var err error
		if macros, err = h.listAll(r); err != nil {
			http.Error(w, "could not list macros", http.StatusInternalServerError)
			return
		}
	}
	rows := make([]map[string]any, 0, len(macros))
	for i, m := range macros {
		actions, _ := uiJSON(m.Actions).([]any)
		if actions == nil {
			actions = []any{}
		}
		rows = append(rows, map[string]any{
			"id":          m.ID,
			"name":        m.Name,
			"description": m.Description,
			"is_shared":   m.IsShared,
			"actions":     actions,
			"order":       i,
			"created_by":  m.CreatedBy,
			"creator":     h.Pages.creator(r, m.CreatedBy),
			"created_at":  uiTimeValue(m.CreatedAt),
			"updated_at":  uiTimeValue(m.UpdatedAt),
		})
	}
	h.Pages.render(w, r, "Escalated/Admin/Macros/Index", map[string]any{"macros": rows}, errs)
}

func (h *MacroHandler) rerender(w http.ResponseWriter, r *http.Request) func(map[string]string) {
	return func(errs map[string]string) { h.renderIndex(w, r, nil, errs) }
}

// Create handles POST /admin/macros.
func (h *MacroHandler) Create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string          `json:"name"`
		Description *string         `json:"description"`
		Actions     json.RawMessage `json:"actions"`
		IsShared    *bool           `json:"is_shared"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		h.Pages.fail(w, r, http.StatusBadRequest, "name is required", map[string]string{"name": requiredMessage("name")}, h.rerender(w, r))
		return
	}

	isShared := true
	if in.IsShared != nil {
		isShared = *in.IsShared
	}
	creator := h.Pages.currentUser(r)
	var creatorPtr *models.UserID
	if !creator.Empty() {
		creatorPtr = &creator
	}

	m := &models.Macro{
		Name:        in.Name,
		Description: in.Description,
		Actions:     macroDefaultJSONArray(models.JSONText(in.Actions)),
		IsShared:    isShared,
		CreatedBy:   creatorPtr,
	}
	if err := h.Service.Create(m); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.Pages.succeed(w, r, h.Pages.path(r, "/admin/macros"), http.StatusCreated, map[string]any{"id": m.ID})
}

// Update handles PATCH /admin/macros/{id}.
func (h *MacroHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := idFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}

	m, err := h.Service.FindByID(id)
	if err != nil || m == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	var in struct {
		Name        *string         `json:"name"`
		Description *string         `json:"description"`
		Actions     json.RawMessage `json:"actions"`
		IsShared    *bool           `json:"is_shared"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}

	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			h.Pages.fail(w, r, http.StatusBadRequest, "name is required", map[string]string{"name": requiredMessage("name")}, h.rerender(w, r))
			return
		}
		m.Name = *in.Name
	}
	if in.Description != nil {
		m.Description = in.Description
	}
	if len(in.Actions) > 0 {
		m.Actions = []byte(in.Actions)
	}
	if in.IsShared != nil {
		m.IsShared = *in.IsShared
	}

	if err := h.Service.Update(m); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.Pages.succeed(w, r, h.Pages.path(r, "/admin/macros"), http.StatusOK, map[string]any{"id": m.ID})
}

// Delete handles DELETE /admin/macros/{id}.
func (h *MacroHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := idFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	if err := h.Service.Delete(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.Pages.succeed(w, r, h.Pages.path(r, "/admin/macros"), http.StatusNoContent, nil)
}

// AgentList handles GET /agent/macros — list visible to the current agent.
func (h *MacroHandler) AgentList(w http.ResponseWriter, r *http.Request) {
	agentID := h.Pages.currentUser(r)
	macros, err := h.Service.ListForAgent(agentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, macros)
}

// AgentApply handles POST /agent/tickets/{ticketId}/macros/{macroId}/apply.
func (h *MacroHandler) AgentApply(w http.ResponseWriter, r *http.Request) {
	ticketID, err := idFromPathName(r, "ticketId")
	if err != nil {
		http.Error(w, "invalid ticket id", http.StatusBadRequest)
		return
	}
	macroID, err := idFromPathName(r, "macroId")
	if err != nil {
		http.Error(w, "invalid macro id", http.StatusBadRequest)
		return
	}

	agentID := h.Pages.currentUser(r)
	macro, err := h.Service.FindByID(macroID)
	// As in the list: shared, or the agent's own.
	if err != nil || macro == nil || !macro.IsShared && (macro.CreatedBy == nil || *macro.CreatedBy != agentID) {
		http.Error(w, "macro not found", http.StatusNotFound)
		return
	}
	if h.Permissions != nil {
		granted, err := h.Permissions(r.Context(), agentID)
		if err != nil {
			http.Error(w, "could not check your permissions", http.StatusInternalServerError)
			return
		}
		missing, valid := macroRefused(r.Context(), h.Service.Tickets, granted, *macro)
		if !valid {
			http.Error(w, "The selected macro is invalid.", http.StatusUnprocessableEntity)
			return
		}
		if missing != "" {
			http.Error(w, "You do not have the required permission: "+missing, http.StatusForbidden)
			return
		}
	}

	if err := h.Service.ApplyContext(r.Context(), macro, ticketID, agentID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// currentAgentID extracts the authenticated agent's id from the request
// context. The actual key depends on the host's auth middleware; falls
// back to 0 (= anonymous / system) if not set.
func currentAgentID(r *http.Request) models.UserID {
	v := r.Context().Value(ctxKeyUserID{})
	if id, ok := v.(models.UserID); ok {
		return id
	}
	if id, ok := v.(string); ok {
		return models.UserID(id)
	}
	if id, ok := v.(int64); ok {
		return models.UserID(strconv.FormatInt(id, 10))
	}
	if id, ok := v.(int); ok {
		return models.UserID(strconv.FormatInt(int64(id), 10))
	}
	return ""
}

// ctxKeyUserID is the canonical context key the host auth middleware
// populates with the current agent/user id. Defined here so all
// handlers in this package can share it.
type ctxKeyUserID struct{}

// defaultJSONArray returns a "[]" RawMessage when raw is empty so the
// DB column is never NULL. Mirrors automation.go's helper of the same
// name (kept duplicated under the same name; both files are in the
// same package, but they live on independent feature branches today;
// once both PRs merge the duplicate will collapse).
//
// (Same-name redeclaration would conflict if both branches landed at
// once. To prevent that, this version is renamed to a macro-prefixed
// variant.)
func macroDefaultJSONArray(raw models.JSONText) []byte {
	if len(raw) == 0 {
		return []byte("[]")
	}
	return []byte(raw)
}

// idFromPathName extracts a named URL parameter as an int64. Used for
// nested routes like /agent/tickets/{ticketId}/macros/{macroId}/apply.
func idFromPathName(r *http.Request, name string) (int64, error) {
	if v := r.PathValue(name); v != "" {
		return strconv.ParseInt(v, 10, 64)
	}
	if v := chi.URLParam(r, name); v != "" {
		return strconv.ParseInt(v, 10, 64)
	}
	return 0, fmt.Errorf("missing path param %q", name)
}
