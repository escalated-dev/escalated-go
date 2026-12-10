package router

import (
	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/handlers"
)

// mcpPages are the agent's "Connect an AI assistant" page and Admin >
// Settings > MCP (docs/mcp.md). Nil without a database or the UI.
type mcpPages struct {
	connect  *handlers.MCPConnectHandler
	settings *handlers.MCPSettingsHandler
}

func newMCPPages(esc *escalated.Escalated) *mcpPages {
	cfg := esc.Config
	tokens := esc.APITokens()
	if tokens == nil || !cfg.UIEnabled {
		return nil
	}
	pages := handlers.PageSupport{
		Renderer:    esc.Renderer,
		RoutePrefix: cfg.RoutePrefix,
		UserID:      cfg.UserIDFunc,
		Users:       handlers.UserLookup{Name: cfg.UserName, Email: cfg.UserEmail},
	}
	settings := esc.MCPSettings()
	return &mcpPages{
		connect:  &handlers.MCPConnectHandler{Settings: settings, Tokens: tokens, Pages: pages, BaseURL: cfg.Notifications.BaseURL},
		settings: &handlers.MCPSettingsHandler{Settings: settings, Store: esc.Store, Pages: pages, BaseURL: cfg.Notifications.BaseURL},
	}
}

// mountMCPAgent adds the connect page and its token endpoints under /agent
// (escalated.agent.mcp.*). Each answers 404 while MCP is off.
func mountMCPAgent(r ticketRoutes, p *mcpPages) {
	if p == nil {
		return
	}
	r.Get("/ai-assistants", p.connect.Index)
	r.Post("/ai-assistants/tokens", p.connect.Store)
	r.Delete("/ai-assistants/tokens/{id}", p.connect.Destroy)
}

// mountMCPSettings adds Admin > Settings > MCP under /admin
// (escalated.admin.settings.mcp and .update).
func mountMCPSettings(r ticketRoutes, p *mcpPages) {
	if p == nil {
		return
	}
	r.Get("/settings/mcp", p.settings.Index)
	r.Post("/settings/mcp", p.settings.Update)
}
