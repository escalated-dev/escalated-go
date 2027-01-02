package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/escalated-dev/escalated-go/access"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

func staffList(w http.ResponseWriter, items any, err error) {
	if err != nil {
		staffError(w, 500)
		return
	}
	writeJSON(w, 200, map[string]any{"data": items})
}

func (h *APIHandler) StaffAgents(w http.ResponseWriter, r *http.Request) {
	if h.Directory == nil {
		staffList(w, []any{}, nil)
		return
	}
	agents, err := h.Directory.ListAgentsForSkillForm(r.Context())
	if agents == nil {
		agents = []SkillFormAgent{}
	}
	staffList(w, agents, err)
}

func (h *APIHandler) StaffCanned(w http.ResponseWriter, r *http.Request) {
	if h.DB == nil {
		staffError(w, 503)
		return
	}
	items, err := h.Canned.ListForAgent(h.userID(r))
	if items == nil {
		items = []models.CannedResponse{}
	}
	staffList(w, items, err)
}

func (h *APIHandler) StaffMacros(w http.ResponseWriter, r *http.Request) {
	if h.DB == nil {
		staffError(w, 503)
		return
	}
	items, err := h.Macros.ListForAgent(h.userID(r))
	data := make([]map[string]any, 0, len(items))
	for i, m := range items {
		data = append(data, map[string]any{"id": m.ID, "name": m.Name, "actions": m.Actions, "order": i})
	}
	staffList(w, data, err)
}

func (h *APIHandler) staffInput(w http.ResponseWriter, r *http.Request) (*models.Ticket, map[string]any) {
	t := h.staffTicket(w, r)
	if t == nil {
		return nil, nil
	}
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		staffError(w, 400)
		return nil, nil
	}
	return t, in
}

func (h *APIHandler) StaffStatus(w http.ResponseWriter, r *http.Request) {
	t, in := h.staffInput(w, r)
	if t == nil {
		return
	}
	uid := h.userID(r)
	status, custom, valid, err := h.tickets.ResolveStatus(r.Context(), in["status"])
	if err != nil {
		staffError(w, 500)
		return
	}
	// Live is reserved for the chat lifecycle.
	if !valid || (status == models.StatusLive && t.Status != status) {
		staffInvalid(w, "status")
		return
	}
	if custom != nil {
		err = h.tickets.SetCustomStatus(r.Context(), t.ID, custom, &uid)
	} else {
		err = h.tickets.ChangeStatus(r.Context(), t.ID, status, &uid)
	}
	if err != nil {
		staffError(w, 500)
		return
	}
	writeJSON(w, 200, map[string]any{"message": "Status updated.", "status": uiStatus(status)})
}

func (h *APIHandler) StaffPriority(w http.ResponseWriter, r *http.Request) {
	t, in := h.staffInput(w, r)
	if t == nil {
		return
	}
	uid := h.userID(r)
	priority, valid := services.PriorityFromValue(in["priority"])
	if !valid {
		staffInvalid(w, "priority")
		return
	}
	if err := h.tickets.ChangePriority(r.Context(), t.ID, priority, &uid); err != nil {
		staffError(w, 500)
		return
	}
	writeJSON(w, 200, map[string]any{"message": "Priority updated.", "priority": uiPriority(priority)})
}

func (h *APIHandler) StaffReply(w http.ResponseWriter, r *http.Request) {
	t, in := h.staffInput(w, r)
	if t == nil {
		return
	}
	body, _ := in["body"].(string)
	if strings.TrimSpace(body) == "" {
		staffInvalid(w, "body")
		return
	}
	internal, ok := in["is_internal_note"].(bool)
	if in["is_internal_note"] != nil && !ok {
		staffInvalid(w, "is_internal_note")
		return
	}
	uid, kind := h.userID(r), "User"
	reply, err := h.tickets.AddReply(r.Context(), t.ID, body, &kind, &uid, internal)
	if err != nil {
		staffError(w, 500)
		return
	}
	writeJSON(w, 201, map[string]any{"data": h.presenter(r).staffReply(r.Context(), t, reply)})
}

func (h *APIHandler) StaffAssign(w http.ResponseWriter, r *http.Request) {
	t, in := h.staffInput(w, r)
	if t == nil {
		return
	}
	if h.Directory == nil {
		staffInvalid(w, "agent_id")
		return
	}
	agents, err := h.Directory.ListAgentsForSkillForm(r.Context())
	if err != nil {
		staffError(w, 500)
		return
	}
	target := fmt.Sprint(in["agent_id"])
	for _, agent := range agents {
		if strconv.FormatInt(agent.ID, 10) != target {
			continue
		}
		uid := h.userID(r)
		if err := h.tickets.Assign(r.Context(), t.ID, models.UserID(target), &uid); err != nil {
			staffInvalid(w, "agent_id")
			return
		}
		writeJSON(w, 200, map[string]string{"message": "Ticket assigned."})
		return
	}
	staffInvalid(w, "agent_id")
}

func (h *APIHandler) StaffMacro(w http.ResponseWriter, r *http.Request) {
	t, in := h.staffInput(w, r)
	if t == nil {
		return
	}
	if h.DB == nil {
		staffError(w, 503)
		return
	}
	id, ok := staffInteger(in["macro_id"])
	if !ok {
		staffInvalid(w, "macro_id")
		return
	}
	uid := h.userID(r)
	items, err := h.Macros.ListForAgent(uid)
	if err != nil {
		staffError(w, 500)
		return
	}
	for _, m := range items {
		if m.ID != id {
			continue
		}
		if !h.allowMacro(w, r, m) {
			return
		}
		if err := h.Macros.ApplyContext(r.Context(), &m, t.ID, uid); err != nil {
			staffError(w, 500)
			return
		}
		writeJSON(w, 200, map[string]string{"message": `Macro "` + m.Name + `" applied.`})
		return
	}
	// Unknown, or neither shared nor the caller's: the same 404 either way.
	staffError(w, 404)
}

// staffInteger reads a JSON integer, or a string of digits, from a decoded body.
func staffInteger(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || n < math.MinInt64 || n > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case string:
		id, err := strconv.ParseInt(n, 10, 64)
		return id, err == nil
	}
	return 0, false
}

// Check the entire plan before dispatch so a denied step cannot leave partial writes.
func (h *APIHandler) allowMacro(w http.ResponseWriter, r *http.Request, m models.Macro) bool {
	if h.Permissions == nil {
		return true
	}
	granted, err := h.Permissions(r.Context(), h.userID(r))
	if err != nil {
		staffError(w, 500)
		return false
	}
	missing, valid := macroRefused(r.Context(), h.tickets, granted, m)
	if !valid {
		staffInvalid(w, "macro_id")
		return false
	}
	if missing != "" {
		staffError(w, 403)
		return false
	}
	return true
}

// macroRefused checks every action of a macro against the user's permissions,
// as each has on its own route. missing is the first one they lack; valid is
// false when the macro cannot be read.
func macroRefused(ctx context.Context, tickets *services.TicketService, granted []string, m models.Macro) (missing string, valid bool) {
	var actions []models.MacroAction
	if len(m.Actions) > 0 && json.Unmarshal(m.Actions, &actions) != nil {
		return "", false
	}
	for _, a := range actions {
		permission := "ticket.edit"
		switch a.Type {
		case "assign":
			permission = "ticket.assign"
		case "note", "add_note":
			permission = "reply.create_internal"
		case "reply", "add_reply", "insert_canned_reply":
			permission = "reply.create"
		case "status", "set_status", "change_status":
			if tickets == nil {
				return "", false
			}
			status, _, ok, err := tickets.ResolveStatus(ctx, a.Value)
			if err != nil || !ok {
				return "", false
			}
			if access.ClosingStatuses[status] {
				permission = "ticket.close"
			}
		}
		if !slices.Contains(granted, permission) {
			return permission, true
		}
	}
	return "", true
}

func (h *APIHandler) StaffDelete(w http.ResponseWriter, r *http.Request) {
	if h.IsAdmin == nil || !h.IsAdmin(r) {
		staffError(w, 403)
		return
	}
	t := h.staffTicket(w, r)
	if t == nil {
		return
	}
	if err := h.store.DeleteTicket(r.Context(), t.ID); err != nil {
		staffError(w, 500)
		return
	}
	writeJSON(w, 200, map[string]any{"message": "Ticket deleted."})
}
