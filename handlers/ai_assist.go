package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services/ai"
	"github.com/escalated-dev/escalated-go/store"
)

// AIAssistHandler serves AI assist (docs/ai-assist.md), after
// escalated-laravel's Agent\AiAssistController and
// Admin\AiAssistSettingsController.
//
// The agent endpoints answer 404 while AI assist or the feature is off, 429
// over the per-agent rate limit and 422 with a readable message when the
// provider fails. Nothing is sent or saved on the ticket: the answer goes
// back to the agent's browser only.
//
// The admin page (Escalated/Admin/Settings/AiAssist) stays reachable while
// the feature is off, so an admin can set it up and turn it on. API keys go
// in and never come out: the page sees api_key_set only, and a blank (or
// masked) key on edit keeps the stored one.
type AIAssistHandler struct {
	AI    *ai.Assist
	Store store.Store
	Pages PageSupport
}

const keyAgainMessage = "Enter the API key again when you change the server it is sent to."

// --- Agent endpoints ---

// SuggestReply handles POST /agent/tickets/{id}/ai/suggest-reply
// (escalated.agent.tickets.ai.suggest-reply): {draft}.
func (h *AIAssistHandler) SuggestReply(w http.ResponseWriter, r *http.Request) {
	h.ticketAnswer(w, r, "suggest_reply", func(t *models.Ticket, agent ai.Agent) (map[string]string, error) {
		base := absoluteURL(r, h.Pages.path(r, "/kb/"))
		text, err := h.AI.SuggestReply(r.Context(), t, agent, func(slug string) string { return base + slug })
		return map[string]string{"draft": text}, err
	})
}

// Summarize handles POST /agent/tickets/{id}/ai/summarize
// (escalated.agent.tickets.ai.summarize): {summary}.
func (h *AIAssistHandler) Summarize(w http.ResponseWriter, r *http.Request) {
	h.ticketAnswer(w, r, "summarize", func(t *models.Ticket, agent ai.Agent) (map[string]string, error) {
		text, err := h.AI.Summarize(r.Context(), t, agent)
		return map[string]string{"summary": text}, err
	})
}

// Rewrite handles POST /agent/ai/rewrite (escalated.agent.ai.rewrite) with
// {text, action, language}: {text}.
func (h *AIAssistHandler) Rewrite(w http.ResponseWriter, r *http.Request) {
	if !h.AI.Settings.FeatureEnabled(r.Context(), "rewrite") {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not found."})
		return
	}
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	text, action, language := in.Get("text"), in.Get("action"), in.Get("language")
	errs := map[string]string{}
	switch {
	case strings.TrimSpace(text) == "":
		errs["text"] = requiredMessage("text")
	case utf8.RuneCountInString(text) > ai.MaxRewriteCharacters:
		errs["text"] = fmt.Sprintf("The text field must not be greater than %d characters.", ai.MaxRewriteCharacters)
	}
	switch {
	case strings.TrimSpace(action) == "":
		errs["action"] = requiredMessage("action")
	case !oneOf(action, ai.RewriteActions):
		errs["action"] = "The selected action is invalid."
	}
	switch {
	case action == "translate" && strings.TrimSpace(language) == "":
		errs["language"] = "The language field is required when action is translate."
	case utf8.RuneCountInString(language) > 60:
		errs["language"] = "The language field must not be greater than 60 characters."
	}
	if len(errs) > 0 {
		validationErrors(w, r, errs, nil)
		return
	}
	h.answer(w, r, func(agent ai.Agent) (map[string]string, error) {
		out, err := h.AI.Rewrite(r.Context(), text, action, language, agent)
		return map[string]string{"text": out}, err
	})
}

func (h *AIAssistHandler) ticketAnswer(w http.ResponseWriter, r *http.Request, feature string, call func(*models.Ticket, ai.Agent) (map[string]string, error)) {
	if !h.AI.Settings.FeatureEnabled(r.Context(), feature) {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not found."})
		return
	}
	// The lookup is limited to the tickets this agent may see, so a hidden
	// ticket answers exactly like a missing one.
	t, err := resolveTicket(r.Context(), h.Store, pathParam(r, "id"))
	if err != nil {
		http.Error(w, "could not load ticket", http.StatusInternalServerError)
		return
	}
	if t == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not found."})
		return
	}
	h.answer(w, r, func(agent ai.Agent) (map[string]string, error) { return call(t, agent) })
}

func (h *AIAssistHandler) agent(r *http.Request) ai.Agent {
	agent := ai.Agent{}
	if h.Pages.UserID != nil {
		agent.ID = h.Pages.UserID(r)
	}
	agent.Name = h.Pages.Users.name(r.Context(), agent.ID)
	return agent
}

func (h *AIAssistHandler) answer(w http.ResponseWriter, r *http.Request, call func(ai.Agent) (map[string]string, error)) {
	agent := h.agent(r)
	if ok, retryAfter := h.AI.Attempt(r.Context(), agent); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"message": "Too many AI requests. Try again in a minute."})
		return
	}
	body, err := call(agent)
	if err != nil {
		var pe *ai.ProviderError
		if errors.As(err, &pe) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": pe.Message})
			return
		}
		http.Error(w, "AI assist failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// --- Admin > Settings > AI assist ---

func (h *AIAssistHandler) settingsURL(r *http.Request) string {
	return h.Pages.path(r, "/admin/settings/ai")
}

// SettingsPage handles GET /admin/settings/ai (escalated.admin.settings.ai):
// Escalated/Admin/Settings/AiAssist with settings, connections, drivers
// and usage.
func (h *AIAssistHandler) SettingsPage(w http.ResponseWriter, r *http.Request) {
	h.renderSettings(w, r, nil)
}

func (h *AIAssistHandler) renderSettings(w http.ResponseWriter, r *http.Request, errs map[string]string) {
	ctx := r.Context()
	connections, err := h.AI.Connections.List(ctx)
	if err != nil {
		http.Error(w, "could not load AI connections", http.StatusInternalServerError)
		return
	}
	rows := make([]map[string]any, 0, len(connections))
	for _, c := range connections {
		rows = append(rows, c.AdminRow())
	}
	usage, err := h.usageRows(r)
	if err != nil {
		http.Error(w, "could not load AI usage", http.StatusInternalServerError)
		return
	}
	props := map[string]any{
		"settings":    h.AI.Settings.All(ctx),
		"connections": rows,
		"drivers":     ai.Drivers,
		"usage":       usage,
	}
	if !h.Pages.wantsPage(r) && errs == nil {
		writeJSON(w, http.StatusOK, props)
		return
	}
	h.Pages.render(w, r, "Escalated/Admin/Settings/AiAssist", props, errs)
}

func attribute(key string) string { return strings.ReplaceAll(key, "_", " ") }

// UpdateSettings handles POST /admin/settings/ai
// (escalated.admin.settings.ai.update). Only the fields sent are saved.
func (h *AIAssistHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	errs := map[string]string{}
	values := map[string]any{}
	for _, key := range ai.SettingKeys {
		raw, sent := in[key]
		if !sent {
			continue
		}
		v := ""
		if len(raw) > 0 {
			v = strings.TrimSpace(raw[0])
		}
		switch key {
		case "ai_default_connection_id":
			if v == "" {
				values[key] = nil
				continue
			}
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				errs[key] = "The ai default connection id field must be an integer."
				continue
			}
			values[key] = id
		case "ai_instructions":
			text := ""
			if len(raw) > 0 {
				text = raw[0]
			}
			if utf8.RuneCountInString(text) > 5000 {
				errs[key] = "The ai instructions field must not be greater than 5000 characters."
				continue
			}
			values[key] = text
		case "ai_max_output_tokens", "ai_requests_per_minute":
			lo, hi := 50, 32000
			if key == "ai_requests_per_minute" {
				lo, hi = 1, 600
			}
			n, err := strconv.Atoi(v)
			switch {
			case err != nil:
				errs[key] = "The " + attribute(key) + " field must be an integer."
			case n < lo:
				errs[key] = fmt.Sprintf("The %s field must be at least %d.", attribute(key), lo)
			case n > hi:
				errs[key] = fmt.Sprintf("The %s field must not be greater than %d.", attribute(key), hi)
			default:
				values[key] = n
			}
		case "ai_temperature":
			f, err := strconv.ParseFloat(v, 64)
			switch {
			case err != nil:
				errs[key] = "The ai temperature field must be a number."
			case f < 0:
				errs[key] = "The ai temperature field must be at least 0."
			case f > 2:
				errs[key] = "The ai temperature field must not be greater than 2."
			default:
				values[key] = f
			}
		default:
			b, ok := parseBoolInput(v)
			if !ok {
				errs[key] = "The " + attribute(key) + " field must be true or false."
				continue
			}
			values[key] = b
		}
	}
	if len(errs) == 0 {
		if id, ok := values["ai_default_connection_id"].(int64); ok {
			c, err := h.AI.Connections.Get(ctx, id)
			if err != nil {
				http.Error(w, "could not load AI connections", http.StatusInternalServerError)
				return
			}
			if c == nil {
				errs["ai_default_connection_id"] = "Choose one of the connections below."
			}
		}
	}
	if len(errs) == 0 && values["ai_enabled"] == true {
		active, err := h.AI.Connections.AnyActive(ctx)
		if err != nil {
			http.Error(w, "could not load AI connections", http.StatusInternalServerError)
			return
		}
		if !active {
			errs["ai_enabled"] = "Add an active connection before turning AI assist on."
		}
	}
	if len(errs) > 0 {
		validationErrors(w, r, errs, func(errs map[string]string) { h.renderSettings(w, r, errs) })
		return
	}
	if err := h.AI.Settings.Save(ctx, values); err != nil {
		http.Error(w, "could not save AI settings", http.StatusInternalServerError)
		return
	}
	if isInertia(r) {
		backTo(w, r, h.settingsURL(r))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": h.AI.Settings.All(ctx)})
}

// parseBoolInput reads a boolean field the way Laravel's boolean rule
// accepts it.
func parseBoolInput(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	}
	return false, false
}

// StoreConnection handles POST /admin/settings/ai/connections
// (escalated.admin.settings.ai.connections.store).
func (h *AIAssistHandler) StoreConnection(w http.ResponseWriter, r *http.Request) {
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	c := &ai.Connection{}
	if errs := validateConnection(in, c); len(errs) > 0 {
		validationErrors(w, r, errs, func(errs map[string]string) { h.renderSettings(w, r, errs) })
		return
	}
	c.APIKey = keyFrom(in)
	if err := h.AI.Connections.Create(r.Context(), c); err != nil {
		h.connectionSaveFailed(w, r, err)
		return
	}
	if isInertia(r) {
		backTo(w, r, h.settingsURL(r))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"connection": c.AdminRow()})
}

// UpdateConnection handles PUT /admin/settings/ai/connections/{id}
// (escalated.admin.settings.ai.connections.update). A blank or masked key
// keeps the stored one, clear_api_key removes it, and a stored key is never
// sent to another server unless the admin types it again.
func (h *AIAssistHandler) UpdateConnection(w http.ResponseWriter, r *http.Request) {
	c, ok := h.connectionFromPath(w, r)
	if !ok {
		return
	}
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	savedBaseURL := c.BaseURL
	if errs := validateConnection(in, c); len(errs) > 0 {
		validationErrors(w, r, errs, func(errs map[string]string) { h.renderSettings(w, r, errs) })
		return
	}
	setKey := false
	clearKey, _ := parseBoolInput(strings.TrimSpace(in.Get("clear_api_key")))
	switch key := keyFrom(in); {
	case clearKey:
		c.APIKey, setKey = "", true
	case key != "":
		c.APIKey, setKey = key, true
	case c.HasKey && movesKey(savedBaseURL, c.BaseURL):
		validationErrors(w, r, map[string]string{"api_key": keyAgainMessage}, func(errs map[string]string) { h.renderSettings(w, r, errs) })
		return
	}
	if err := h.AI.Connections.Update(r.Context(), c, setKey); err != nil {
		h.connectionSaveFailed(w, r, err)
		return
	}
	if isInertia(r) {
		backTo(w, r, h.settingsURL(r))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": c.AdminRow()})
}

// DestroyConnection handles DELETE /admin/settings/ai/connections/{id}
// (escalated.admin.settings.ai.connections.destroy). Deleting the default
// connection clears the default.
func (h *AIAssistHandler) DestroyConnection(w http.ResponseWriter, r *http.Request) {
	c, ok := h.connectionFromPath(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if id := h.AI.Settings.DefaultConnectionID(ctx); id != nil && *id == c.ID {
		if err := h.AI.Settings.Save(ctx, map[string]any{"ai_default_connection_id": nil}); err != nil {
			http.Error(w, "could not save AI settings", http.StatusInternalServerError)
			return
		}
	}
	if err := h.AI.Connections.Delete(ctx, c.ID); err != nil {
		http.Error(w, "could not delete the connection", http.StatusInternalServerError)
		return
	}
	if isInertia(r) {
		backTo(w, r, h.settingsURL(r))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *AIAssistHandler) connectionFromPath(w http.ResponseWriter, r *http.Request) (*ai.Connection, bool) {
	id, err := strconv.ParseInt(pathParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	c, err := h.AI.Connections.Get(r.Context(), id)
	if err != nil {
		http.Error(w, "could not load the connection", http.StatusInternalServerError)
		return nil, false
	}
	if c == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	return c, true
}

func (h *AIAssistHandler) connectionSaveFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ai.ErrNoSecret) {
		validationErrors(w, r, map[string]string{"api_key": "API keys cannot be saved until the install has a secret (Config.Access.Secret)."},
			func(errs map[string]string) { h.renderSettings(w, r, errs) })
		return
	}
	http.Error(w, "could not save the connection", http.StatusInternalServerError)
}

// Test handles POST /admin/settings/ai/test (escalated.admin.settings.ai.test):
// a one-line prompt to a saved connection (connection_id), the form's
// unsaved fields, or both (a blank key then uses the saved one). Not logged.
func (h *AIAssistHandler) Test(w http.ResponseWriter, r *http.Request) {
	c, ok := h.connectionFromRequest(w, r, true)
	if !ok {
		return
	}
	ctx := r.Context()
	tokens := h.AI.Settings.Int(ctx, "ai_max_output_tokens")
	tokens = max(16, min(200, tokens))
	started := time.Now()
	result, err := h.AI.Client.Complete(ctx, c,
		"You are checking that an API connection works. Answer with the single word OK.",
		"Reply with OK.", tokens, h.AI.Settings.Float(ctx, "ai_temperature"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": providerMessage(err)})
		return
	}
	model := result.Model
	if model == "" {
		model = c.Model
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": fmt.Sprintf("Connected. The model answered in %d ms.", time.Since(started).Milliseconds()),
		"model":   model,
	})
}

// Models handles POST /admin/settings/ai/models
// (escalated.admin.settings.ai.models), the "Fetch models" button: {models}.
func (h *AIAssistHandler) Models(w http.ResponseWriter, r *http.Request) {
	c, ok := h.connectionFromRequest(w, r, false)
	if !ok {
		return
	}
	list, err := h.AI.Client.Models(r.Context(), c)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": providerMessage(err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": list})
}

func providerMessage(err error) string {
	var pe *ai.ProviderError
	if errors.As(err, &pe) {
		return pe.Message
	}
	return "The request to the provider failed."
}

// Usage handles GET /admin/settings/ai/usage
// (escalated.admin.settings.ai.usage): {data}, the last 100 requests,
// newest first, never the prompt or response text.
func (h *AIAssistHandler) Usage(w http.ResponseWriter, r *http.Request) {
	rows, err := h.usageRows(r)
	if err != nil {
		http.Error(w, "could not load AI usage", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows})
}

func (h *AIAssistHandler) usageRows(r *http.Request) ([]map[string]any, error) {
	ctx := r.Context()
	requests, err := h.AI.Requests.Recent(ctx)
	if err != nil {
		return nil, err
	}
	names := map[models.UserID]string{}
	rows := make([]map[string]any, 0, len(requests))
	for _, q := range requests {
		var agent any
		if q.UserID != nil {
			name, seen := names[*q.UserID]
			if !seen {
				name = h.Pages.Users.name(ctx, *q.UserID)
				if name == "" {
					name = "#" + string(*q.UserID)
				}
				names[*q.UserID] = name
			}
			agent = name
		}
		created := q.CreatedAt
		rows = append(rows, map[string]any{
			"id":            q.ID,
			"created_at":    isoTime(&created),
			"agent":         agent,
			"feature":       q.Feature,
			"connection":    q.ConnectionName,
			"model":         nullable(q.Model),
			"input_tokens":  q.InputTokens,
			"output_tokens": q.OutputTokens,
			"duration_ms":   q.DurationMS,
			"status":        q.Status,
			"error":         nullable(q.Error),
		})
	}
	return rows, nil
}

var maskedKey = regexp.MustCompile(`^.{0,3}\*{3,}$`)

// keyFrom is the key the admin typed, or "" for "keep the stored key".
func keyFrom(in url.Values) string {
	key := strings.TrimSpace(in.Get("api_key"))
	if maskedKey.MatchString(key) {
		return ""
	}
	return key
}

// movesKey reports whether a saved key would go to a different server than
// it was saved for. A key is never sent to a new server unless the admin
// types it again, so an admin who cannot read the key cannot redirect it
// somewhere they can.
func movesKey(from, to string) bool {
	origin := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		return strings.ToLower(u.Scheme + "://" + u.Hostname() + ":" + u.Port())
	}
	return origin(from) != origin(to)
}

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && !strings.ContainsAny(raw, " \t\r\n")
}

// validateConnection checks a connection form and copies it onto c.
func validateConnection(in url.Values, c *ai.Connection) map[string]string {
	errs := map[string]string{}
	name := in.Get("name")
	switch {
	case strings.TrimSpace(name) == "":
		errs["name"] = requiredMessage("name")
	case utf8.RuneCountInString(name) > 100:
		errs["name"] = "The name field must not be greater than 100 characters."
	}
	driver := in.Get("driver")
	switch {
	case driver == "":
		errs["driver"] = requiredMessage("driver")
	case !oneOf(driver, ai.Drivers):
		errs["driver"] = "The selected driver is invalid."
	}
	baseURL := strings.TrimSpace(in.Get("base_url"))
	switch {
	case baseURL == "":
		errs["base_url"] = requiredMessage("base url")
	case utf8.RuneCountInString(baseURL) > 500:
		errs["base_url"] = "The base url field must not be greater than 500 characters."
	case !validURL(baseURL):
		errs["base_url"] = "The base url field must be a valid URL."
	}
	if utf8.RuneCountInString(in.Get("api_key")) > 2000 {
		errs["api_key"] = "The api key field must not be greater than 2000 characters."
	}
	model := strings.TrimSpace(in.Get("model"))
	switch {
	case model == "":
		errs["model"] = requiredMessage("model")
	case utf8.RuneCountInString(model) > 200:
		errs["model"] = "The model field must not be greater than 200 characters."
	}
	active := true
	if raw, sent := in["is_active"]; sent && len(raw) > 0 {
		b, ok := parseBoolInput(strings.TrimSpace(raw[0]))
		if !ok {
			errs["is_active"] = "The is active field must be true or false."
		}
		active = b
	}
	if len(errs) > 0 {
		return errs
	}
	c.Name = name
	c.Driver = driver
	c.BaseURL = strings.TrimRight(baseURL, "/")
	c.Model = model
	c.IsActive = active
	return nil
}

// connectionFromRequest builds the connection Test and Models use: a saved
// one (connection_id) with any form fields laid over it, or the form alone.
func (h *AIAssistHandler) connectionFromRequest(w http.ResponseWriter, r *http.Request, requireModel bool) (*ai.Connection, bool) {
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return nil, false
	}
	errs := map[string]string{}
	rawID := strings.TrimSpace(in.Get("connection_id"))
	var id int64
	if rawID != "" {
		if id, err = strconv.ParseInt(rawID, 10, 64); err != nil {
			errs["connection_id"] = "The connection id field must be an integer."
		}
	}
	driver := strings.TrimSpace(in.Get("driver"))
	switch {
	case driver == "" && rawID == "":
		errs["driver"] = "The driver field is required when connection id is not present."
	case driver != "" && !oneOf(driver, ai.Drivers):
		errs["driver"] = "The selected driver is invalid."
	}
	baseURL := strings.TrimSpace(in.Get("base_url"))
	switch {
	case baseURL == "" && rawID == "":
		errs["base_url"] = "The base url field is required when connection id is not present."
	case utf8.RuneCountInString(baseURL) > 500:
		errs["base_url"] = "The base url field must not be greater than 500 characters."
	case baseURL != "" && !validURL(baseURL):
		errs["base_url"] = "The base url field must be a valid URL."
	}
	if utf8.RuneCountInString(in.Get("api_key")) > 2000 {
		errs["api_key"] = "The api key field must not be greater than 2000 characters."
	}
	model := strings.TrimSpace(in.Get("model"))
	switch {
	case requireModel && model == "" && rawID == "":
		errs["model"] = "The model field is required when connection id is not present."
	case utf8.RuneCountInString(model) > 200:
		errs["model"] = "The model field must not be greater than 200 characters."
	}
	if len(errs) > 0 {
		validationErrors(w, r, errs, nil)
		return nil, false
	}

	c := &ai.Connection{}
	var saved *ai.Connection
	if rawID != "" {
		saved, err = h.AI.Connections.Get(r.Context(), id)
		if err != nil {
			http.Error(w, "could not load the connection", http.StatusInternalServerError)
			return nil, false
		}
		if saved == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not found."})
			return nil, false
		}
		copied := *saved
		c = &copied
	}
	if driver != "" {
		c.Driver = driver
	}
	if baseURL != "" {
		c.BaseURL = strings.TrimRight(baseURL, "/")
	}
	if model != "" {
		c.Model = model
	}
	if key := keyFrom(in); key != "" {
		c.APIKey, c.KeyUnreadable = key, false
	} else if saved != nil && saved.HasKey && movesKey(saved.BaseURL, c.BaseURL) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": keyAgainMessage})
		return nil, false
	}
	if requireModel && strings.TrimSpace(c.Model) == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Enter a model first."})
		return nil, false
	}
	return c, true
}
