package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

// StaffAPI supplies host lookups for the shared staff API.
type StaffAPI struct {
	Users       UserLookup
	Directory   SkillAgentDirectory
	Macros      *services.MacroService
	Canned      *services.CannedResponseService
	DB          *sql.DB
	Prefix      string
	IsAdmin     func(*http.Request) bool
	Permissions func(context.Context, models.UserID) ([]string, error)
}

func staffInvalid(w http.ResponseWriter, fields ...string) {
	errs := map[string][]string{}
	for _, k := range fields {
		errs[k] = []string{"The supplied value is invalid."}
	}
	writeJSON(w, 422, map[string]any{"message": "The given data was invalid.", "errors": errs})
}

func staffError(w http.ResponseWriter, status int) {
	msg := http.StatusText(status)
	writeJSON(w, status, map[string]string{"message": msg, "error": msg})
}

func (h *APIHandler) ValidateStaff(host *AuthHandler, enabled bool) http.HandlerFunc {
	if !enabled {
		return host.Validate
	}
	return func(w http.ResponseWriter, r *http.Request) {
		id := APITokenFrom(r.Context())
		if id == nil {
			if host.auth.Validate != nil {
				host.Validate(w, r)
				return
			}
			staffError(w, 401)
			return
		}
		token := id.Token
		user := h.presenter(r).staff(r.Context(), &token.UserID)
		writeJSON(w, 200, map[string]any{"user": user, "abilities": token.Abilities, "is_agent": id.Agent(), "is_admin": id.Admin(), "token_name": token.Name, "expires_at": token.ExpiresAt})
	}
}

func staffFilters(w http.ResponseWriter, r *http.Request, f *models.TicketFilters) bool {
	q := r.URL.Query()
	if raw := q.Get("status"); raw != "" {
		status, ok := parseStatus(raw)
		if !ok {
			staffInvalid(w, "status")
			return false
		}
		f.Status = &status
	}
	if raw := q.Get("priority"); raw != "" {
		priority, ok := parsePriority(raw)
		if !ok {
			staffInvalid(w, "priority")
			return false
		}
		f.Priority = &priority
	}
	if raw := q.Get("updated_since"); raw != "" {
		since, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			staffInvalid(w, "updated_since")
			return false
		}
		f.UpdatedSince = &since
	}
	f.Open = q.Get("open") == "1" || q.Get("open") == "true"
	if f.Limit <= 0 {
		f.Limit = 15
	}
	if q.Has("per_page") {
		n, err := strconv.Atoi(q.Get("per_page"))
		if err != nil || n < 1 || n > 100 {
			staffInvalid(w, "per_page")
			return false
		}
		f.Limit = n
	}
	if q.Has("page") {
		page, err := strconv.Atoi(q.Get("page"))
		if err != nil || page < 1 || page > 2147483647/f.Limit {
			staffInvalid(w, "page")
			return false
		}
		f.Offset = (page - 1) * f.Limit
	}
	return true
}

func (h *APIHandler) staffTicket(w http.ResponseWriter, r *http.Request) *models.Ticket {
	ref := pathParam(r, "id")
	var t *models.Ticket
	id, err := idFromPath(r)
	if err == nil {
		t, err = h.tickets.Get(r.Context(), id)
	} else if ref != "" {
		t, err = h.store.GetTicketByReference(r.Context(), ref)
	} else {
		staffError(w, 400)
		return nil
	}
	if err != nil {
		staffError(w, 500)
		return nil
	}
	if t == nil {
		staffError(w, 404)
	}
	return t
}

func (h *APIHandler) presenter(r *http.Request) *uiPresenter {
	p := newUIPresenter(r, h.store, h.Users, h.RoutePrefix)
	if h.tickets != nil {
		p.statuses = h.tickets.Statuses
	}
	return p
}

func (h *APIHandler) staffRows(r *http.Request, tickets []*models.Ticket) []map[string]any {
	data := make([]map[string]any, 0, len(tickets))
	for _, t := range tickets {
		data = append(data, h.staffRow(r, t))
	}
	return data
}

func staffLabel(slug string) string {
	if slug == "" {
		return ""
	}
	return strings.ToUpper(slug[:1]) + strings.ReplaceAll(slug[1:], "_", " ")
}

func (h *APIHandler) staffRow(r *http.Request, t *models.Ticket) map[string]any {
	row := h.presenter(r).ticketRow(r.Context(), t)
	row["status_label"] = staffLabel(uiStatus(t.Status))
	row["priority_label"] = staffLabel(uiPriority(t.Priority))
	row["sla_breached"] = firstResponseBreached(t) || resolutionBreached(t)
	if _, ok := row["last_customer_reply_at"]; !ok {
		row["last_customer_reply_at"] = nil
	}
	return row
}

func (h *APIHandler) staffDetail(r *http.Request, t *models.Ticket, replies []*models.Reply, activities []*models.Activity) map[string]any {
	ctx := r.Context()
	row := h.staffRow(r, t)
	p := h.presenter(r)
	req := p.requester(ctx, t)
	req["kind"], req["id"] = "guest", nil
	if t.RequesterID != nil {
		req["kind"], req["id"] = "user", t.RequesterID
	} else if t.ContactID != nil {
		req["kind"], req["id"] = "contact", t.ContactID
	}
	row["requester"] = req
	row["description"] = t.Description
	if row["channel"] == nil {
		row["channel"] = models.ChannelWeb
	}
	row["metadata"] = t.Metadata
	row["external_reference"] = nil
	q := uiQueries{DB: h.DB, Prefix: h.Prefix}
	row["followers_count"] = q.followersCount(ctx, t.ID)
	row["is_following"] = q.isFollowing(ctx, t.ID, h.userID(r))
	actions := h.customActionsFor(r, t, h.userID(r))
	if actions == nil {
		actions = []map[string]any{}
	}
	row["custom_actions"] = actions
	row["sla"] = map[string]any{"first_response_due_at": row["first_response_due_at"], "first_response_at": row["first_response_at"], "first_response_breached": firstResponseBreached(t), "resolution_due_at": row["resolution_due_at"], "resolution_breached": resolutionBreached(t)}
	thread := make([]map[string]any, 0, len(replies))
	for _, reply := range replies {
		thread = append(thread, p.staffReply(ctx, t, reply))
	}
	row["replies"] = thread
	history := make([]map[string]any, 0, len(activities))
	for _, a := range activities {
		history = append(history, p.activity(ctx, a))
	}
	row["activities"] = history
	row["attachments"] = p.ticketAttachments(ctx, t.ID)
	return row
}
