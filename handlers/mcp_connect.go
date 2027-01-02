package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

// mcpTokenNameMax is the longest connection name an agent may give.
const mcpTokenNameMax = 64

// MCPConnectHandler is the agent's "Connect an AI assistant" page,
// Escalated/Agent/ConnectAiAssistant, and its token endpoints
// (escalated-laravel McpConnectionController, docs/mcp.md).
//
// Creating a token answers JSON with the plain-text token, once: only its
// digest is stored. The tokens are API tokens of kind mcp with the agent
// ability, named "MCP: <name>", and work only on the MCP endpoint. Every
// route answers 404 while MCP is off.
type MCPConnectHandler struct {
	Settings *MCPSettings
	Tokens   *services.APITokenService
	Pages    PageSupport
	BaseURL  string
}

func (h *MCPConnectHandler) off(w http.ResponseWriter, r *http.Request) bool {
	if h.Settings.Enabled(r.Context()) && h.Tokens != nil {
		return false
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	return true
}

// Index handles GET /agent/ai-assistants (escalated.agent.mcp.index).
func (h *MCPConnectHandler) Index(w http.ResponseWriter, r *http.Request) {
	if h.off(w, r) {
		return
	}
	uid := h.Pages.currentUser(r)
	tokens, err := h.Tokens.ListOwned(r.Context(), uid, models.APITokenKindMCP)
	if err != nil {
		http.Error(w, "could not list your connections", http.StatusInternalServerError)
		return
	}
	rows := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		rows = append(rows, mcpTokenRow(t))
	}
	props := map[string]any{
		"mcp_url":             MCPEndpointURL(r, h.BaseURL, h.Pages.RoutePrefix),
		"tokens":              rows,
		"create_url":          h.Pages.path(r, "/agent/ai-assistants/tokens"),
		"revoke_url_template": h.Pages.path(r, "/agent/ai-assistants/tokens/__ID__"),
		"settings": map[string]any{
			"allow_customer_replies": h.Settings.AllowCustomerReplies(r.Context()),
			"allow_ticket_updates":   h.Settings.AllowTicketUpdates(r.Context()),
		},
	}
	if !h.Pages.wantsPage(r) {
		writeJSON(w, http.StatusOK, props)
		return
	}
	h.Pages.render(w, r, "Escalated/Agent/ConnectAiAssistant", props, nil)
}

// Store handles POST /agent/ai-assistants/tokens
// (escalated.agent.mcp.tokens.store) with name (1 to 64 characters): 201
// {token, plain_text_token, mcp_url}, the only time the token is sent.
func (h *MCPConnectHandler) Store(w http.ResponseWriter, r *http.Request) {
	if h.off(w, r) {
		return
	}
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid input", http.StatusBadRequest)
		return
	}
	raw := in["name"]
	name := ""
	if len(raw) == 1 {
		name = strings.TrimSpace(raw[0])
	}
	switch {
	case len(raw) > 1:
		validationErrors(w, r, map[string]string{"name": "The name field must be a string."}, nil)
		return
	case name == "":
		validationErrors(w, r, map[string]string{"name": requiredMessage("name")}, nil)
		return
	case utf8.RuneCountInString(name) > mcpTokenNameMax:
		validationErrors(w, r, map[string]string{"name": "The name field must not be greater than 64 characters."}, nil)
		return
	}
	uid := h.Pages.currentUser(r)
	if uid.Empty() {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Unauthenticated."})
		return
	}
	token, plain, err := h.Tokens.CreateKind(r.Context(), uid, MCPTokenNamePrefix+name, []string{models.APITokenAbilityAgent}, nil, models.APITokenKindMCP)
	if err != nil {
		http.Error(w, "could not create the token", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store, private")
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":            mcpTokenRow(token),
		"plain_text_token": plain,
		"mcp_url":          MCPEndpointURL(r, h.BaseURL, h.Pages.RoutePrefix),
	})
}

// Destroy handles DELETE /agent/ai-assistants/tokens/{id}
// (escalated.agent.mcp.tokens.destroy). Another user's token, or one that is
// not an MCP token, is a 404.
func (h *MCPConnectHandler) Destroy(w http.ResponseWriter, r *http.Request) {
	if h.off(w, r) {
		return
	}
	id, err := strconv.ParseInt(pathParam(r, "id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	token, err := h.Tokens.Get(r.Context(), id)
	if err != nil {
		http.Error(w, "could not revoke the token", http.StatusInternalServerError)
		return
	}
	uid := h.Pages.currentUser(r)
	if token == nil || token.Kind != models.APITokenKindMCP || uid.Empty() || token.UserID != uid {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	if _, err := h.Tokens.Delete(r.Context(), id); err != nil {
		http.Error(w, "could not revoke the token", http.StatusInternalServerError)
		return
	}
	if isInertia(r) {
		backTo(w, r, h.Pages.path(r, "/agent/ai-assistants"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "Token revoked."})
}

// mcpTokenRow is a token as the page lists it: never the token or its
// digest, and the name without the "MCP: " prefix.
func mcpTokenRow(t *models.APIToken) map[string]any {
	created := t.CreatedAt
	return map[string]any{
		"id":           t.ID,
		"name":         strings.TrimPrefix(t.Name, MCPTokenNamePrefix),
		"created_at":   mcpTime(&created),
		"last_used_at": mcpTime(t.LastUsedAt),
		"expires_at":   mcpTime(t.ExpiresAt),
	}
}
