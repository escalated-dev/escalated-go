package escalated

import (
	"context"
	"net/http"
	"strings"

	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/middleware"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/renderer"
	"github.com/escalated-dev/escalated-go/services"
)

// The environment fallbacks for the MCP settings, read through
// Config.Getenv when MCPConfig.Defaults does not set them.
const (
	EnvMCPEnabled              = "ESCALATED_MCP_ENABLED"
	EnvMCPAllowCustomerReplies = "ESCALATED_MCP_ALLOW_CUSTOMER_REPLIES"
	EnvMCPAllowTicketUpdates   = "ESCALATED_MCP_ALLOW_TICKET_UPDATES"
)

// MCPConfig configures the MCP server (docs/mcp.md). Its three switches are
// admin settings (Admin > Settings > MCP); Defaults are their fallbacks
// until an admin saves the page.
type MCPConfig struct {
	// Defaults are the fallbacks for mcp_enabled (off),
	// mcp_allow_customer_replies (off) and mcp_allow_ticket_updates (on),
	// keyed like them ("mcp_enabled": "1"). A key not set here reads
	// ESCALATED_MCP_ENABLED, ESCALATED_MCP_ALLOW_CUSTOMER_REPLIES or
	// ESCALATED_MCP_ALLOW_TICKET_UPDATES. A value an admin saved wins.
	Defaults map[string]string

	// AllowedOrigins lists extra browser origins (scheme://host[:port])
	// allowed to call the endpoint. Requests without an Origin header (every
	// desktop and command-line client) and from this server's own origin
	// (or Notifications.BaseURL's) are always allowed.
	AllowedOrigins []string

	// RequestsPerMinute caps each token's requests; zero means 60. Over it
	// the endpoint answers 429 with Retry-After.
	RequestsPerMinute int

	// RateLimitStore counts the requests. Nil counts in memory, per process;
	// give several instances a shared store.
	RateLimitStore middleware.GuestRateLimitStore
}

// MCPSettings reads the MCP settings: the admin's saved values, else
// Config.MCP.Defaults and the ESCALATED_MCP_* environment.
func (e *Escalated) MCPSettings() *handlers.MCPSettings {
	defaults := map[string]string{}
	for k, v := range e.Config.MCP.Defaults {
		defaults[k] = v
	}
	for key, env := range map[string]string{
		handlers.SettingMCPEnabled:              EnvMCPEnabled,
		handlers.SettingMCPAllowCustomerReplies: EnvMCPAllowCustomerReplies,
		handlers.SettingMCPAllowTicketUpdates:   EnvMCPAllowTicketUpdates,
	} {
		if _, ok := defaults[key]; !ok {
			if v := strings.TrimSpace(e.Config.getenv(env)); v != "" {
				defaults[key] = v
			}
		}
	}
	return &handlers.MCPSettings{Store: e.Store, Defaults: defaults}
}

// mcpPath is the MCP endpoint's path.
func (e *Escalated) mcpPath() string {
	prefix := strings.TrimRight(e.Config.RoutePrefix, "/")
	if prefix == "" {
		prefix = "/escalated"
	}
	return prefix + "/api/mcp"
}

// mcpRateLimitStore is the per-token request counter, one per Escalated so
// both routers share it.
func (e *Escalated) mcpRateLimitStore() handlers.MCPRateLimitStore {
	e.mcpOnce.Do(func() {
		if e.Config.MCP.RateLimitStore != nil {
			e.mcpLimiter = e.Config.MCP.RateLimitStore
			return
		}
		e.mcpLimiter = middleware.NewMemoryGuestRateLimitStore()
	})
	return e.mcpLimiter
}

// mcpGuard is what runs in front of the endpoint: on/off, origin, token and
// rate limit. MCP tokens and any other API token with the agent ability are
// accepted, whatever APITokensEnabled says; a bearer value the package did
// not issue is refused.
func (e *Escalated) mcpGuard() *handlers.MCPGuard {
	return &handlers.MCPGuard{
		Settings: e.MCPSettings(),
		Auth: &handlers.APITokenAuth{
			Tokens:      e.APITokens(),
			Owner:       e.Config.APITokenOwner,
			MCPEndpoint: true,
		},
		BaseURL:           e.Config.Notifications.BaseURL,
		AllowedOrigins:    e.Config.MCP.AllowedOrigins,
		RequestsPerMinute: e.Config.MCP.RequestsPerMinute,
		Limiter:           e.mcpRateLimitStore(),
	}
}

// MCPHandler is the MCP endpoint's JSON-RPC server, acting through tickets
// (the router's ticket service, so writes fire the usual events). Nil
// without a database.
func (e *Escalated) MCPHandler(tickets *services.TicketService) *handlers.MCPHandler {
	cfg := e.Config
	if cfg.DB == nil {
		return nil
	}
	canned := services.NewCannedResponseService(cfg.DB, nil)
	canned.Prefix = cfg.TablePrefix
	h := &handlers.MCPHandler{
		Permissions: cfg.StaffPermissions,
		Store:       e.Store,
		Tickets:     tickets,
		Settings:    e.MCPSettings(),
		Canned:      canned,
		UserName:    cfg.UserName,
		UserEmail:   cfg.UserEmail,
		Owner:       cfg.APITokenOwner,
		DB:          cfg.DB,
		Prefix:      cfg.TablePrefix,
		RoutePrefix: cfg.RoutePrefix,
		BaseURL:     cfg.Notifications.BaseURL,
		UIEnabled:   cfg.UIEnabled,
	}
	if panel := e.AgentPanel(); panel != nil {
		h.KBSearch = panel.KBSearch
	}
	if e.Features.RolesPermissions {
		roles := e.Roles()
		h.Permissions = func(ctx context.Context, id models.UserID) ([]string, error) {
			return roles.PermissionsOf(ctx, id)
		}
	}
	return h
}

// mcpShare shares escalated.mcp_connect_url, the agent's "Connect an AI
// assistant" page, with staff pages while MCP is on, so the agent rail links
// to it.
func (e *Escalated) mcpShare(next http.Handler) http.Handler {
	cfg := e.Config
	if !cfg.UIEnabled || cfg.DB == nil {
		return next
	}
	settings := e.MCPSettings()
	page := strings.TrimSuffix(e.mcpPath(), "/api/mcp") + "/agent/ai-assistants"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !cfg.AgentCheck(r) && !cfg.AdminCheck(r) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		ctx = renderer.WithShared(ctx, "escalated", func() any {
			if !settings.Enabled(ctx) {
				return map[string]any{}
			}
			return map[string]any{"mcp_connect_url": page}
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
