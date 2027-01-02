package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/escalated-dev/escalated-go/internal/mountpath"
	"github.com/escalated-dev/escalated-go/store"
)

// The MCP server's admin settings (Admin > Settings > MCP, docs/mcp.md).
const (
	SettingMCPEnabled              = "mcp_enabled"
	SettingMCPAllowCustomerReplies = "mcp_allow_customer_replies"
	SettingMCPAllowTicketUpdates   = "mcp_allow_ticket_updates"
)

// MCPTokenNamePrefix starts the name of every token made on the connect page.
const MCPTokenNamePrefix = "MCP: "

// mcpSettingKeys are the settings in the order the page lists them.
var mcpSettingKeys = []string{SettingMCPEnabled, SettingMCPAllowCustomerReplies, SettingMCPAllowTicketUpdates}

// mcpBuiltInDefaults: off, no customer replies, ticket updates allowed.
var mcpBuiltInDefaults = map[string]bool{
	SettingMCPEnabled:              false,
	SettingMCPAllowCustomerReplies: false,
	SettingMCPAllowTicketUpdates:   true,
}

// MCPSettings reads the MCP settings: the value an admin saved in the
// settings store, else Defaults (the host's Config.MCP.Defaults and the
// ESCALATED_MCP_* environment), else off, off and on. A store that cannot be
// read gives the fallbacks, so an install whose settings table is missing
// keeps MCP off.
type MCPSettings struct {
	Store    store.Store
	Defaults map[string]string
}

func (s *MCPSettings) bool(ctx context.Context, key string) bool {
	if s == nil {
		return mcpBuiltInDefaults[key]
	}
	if s.Store != nil {
		if v, err := s.Store.GetSetting(ctx, key); err == nil {
			if b, ok := parseSettingBool(v); ok {
				return b
			}
		}
	}
	if b, ok := parseSettingBool(s.Defaults[key]); ok {
		return b
	}
	return mcpBuiltInDefaults[key]
}

// parseSettingBool reads "1", "true", "on", "yes" and "0", "false", "off",
// "no"; anything else (an unset value) is not a setting.
func parseSettingBool(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true, true
	case "0", "false", "off", "no":
		return false, true
	}
	return false, false
}

// Enabled reports whether the endpoint and the connect page exist.
func (s *MCPSettings) Enabled(ctx context.Context) bool { return s.bool(ctx, SettingMCPEnabled) }

// AllowCustomerReplies reports whether reply_to_customer is offered.
func (s *MCPSettings) AllowCustomerReplies(ctx context.Context) bool {
	return s.bool(ctx, SettingMCPAllowCustomerReplies)
}

// AllowTicketUpdates reports whether update_ticket is offered.
func (s *MCPSettings) AllowTicketUpdates(ctx context.Context) bool {
	return s.bool(ctx, SettingMCPAllowTicketUpdates)
}

// All is the three settings as the admin page shows them.
func (s *MCPSettings) All(ctx context.Context) map[string]any {
	out := make(map[string]any, len(mcpSettingKeys))
	for _, key := range mcpSettingKeys {
		out[key] = s.bool(ctx, key)
	}
	return out
}

// MCPEndpointURL is the URL an MCP client connects to: BaseURL (the host's
// public URL, Config.Notifications.BaseURL) when set, else the request's
// own origin, then {RoutePrefix}/api/mcp.
func MCPEndpointURL(r *http.Request, baseURL, routePrefix string) string {
	path := mcpPrefix(routePrefix) + "/api/mcp"
	if base := strings.TrimRight(strings.TrimSpace(baseURL), "/"); base != "" {
		return base + path
	}
	return absoluteURL(r, mountpath.Base(r.Context())+path)
}

func mcpPrefix(routePrefix string) string {
	if routePrefix == "" {
		return "/escalated"
	}
	return strings.TrimRight(routePrefix, "/")
}

// MCPSettingsHandler is Admin > Settings > MCP: Escalated/Admin/Settings/Mcp
// (escalated-laravel McpSettingsController).
type MCPSettingsHandler struct {
	Settings *MCPSettings
	Store    store.Store
	Pages    PageSupport
	BaseURL  string
}

// Index handles GET /admin/settings/mcp (escalated.admin.settings.mcp).
func (h *MCPSettingsHandler) Index(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, nil)
}

func (h *MCPSettingsHandler) render(w http.ResponseWriter, r *http.Request, errs map[string]string) {
	props := map[string]any{
		"settings":    h.Settings.All(r.Context()),
		"mcp_url":     MCPEndpointURL(r, h.BaseURL, h.Pages.RoutePrefix),
		"connect_url": h.Pages.path(r, "/agent/ai-assistants"),
		"update_url":  mountpath.Admin(r.Context(), mcpPrefix(h.Pages.RoutePrefix)) + "/settings/mcp",
	}
	if !h.Pages.wantsPage(r) {
		writeJSON(w, http.StatusOK, props)
		return
	}
	h.Pages.render(w, r, "Escalated/Admin/Settings/Mcp", props, errs)
}

// Update handles POST /admin/settings/mcp (escalated.admin.settings.mcp.update):
// all three settings, each a boolean.
func (h *MCPSettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid input", http.StatusBadRequest)
		return
	}
	errs := map[string]string{}
	values := map[string]string{}
	for _, key := range mcpSettingKeys {
		raw, sent := in[key]
		if !sent || len(raw) == 0 || strings.TrimSpace(raw[0]) == "" {
			errs[key] = requiredMessage(key)
			continue
		}
		b, ok := parseInputBool(raw[0])
		if !ok || len(raw) > 1 {
			errs[key] = "The " + key + " field must be true or false."
			continue
		}
		values[key] = "0"
		if b {
			values[key] = "1"
		}
	}
	if len(errs) > 0 {
		validationErrors(w, r, errs, func(errs map[string]string) { h.render(w, r, errs) })
		return
	}
	for _, key := range mcpSettingKeys {
		if err := h.Store.SetSetting(r.Context(), key, values[key]); err != nil {
			http.Error(w, "could not save the MCP settings", http.StatusInternalServerError)
			return
		}
	}
	if isInertia(r) {
		backTo(w, r, h.Pages.path(r, "/admin/settings/mcp"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": h.Settings.All(r.Context())})
}

// parseInputBool reads a boolean field the way Laravel's boolean rule does:
// true, false, 1, 0, "1", "0", "true" and "false".
func parseInputBool(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	}
	return false, false
}
