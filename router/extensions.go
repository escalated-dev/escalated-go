package router

import (
	"net/http"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/middleware"
)

func newExtensions(esc *escalated.Escalated) *handlers.ExtensionHandler {
	c := esc.Config
	if !c.UIEnabled || !c.APITokensEnabled || c.APITokenOwner == nil || esc.APITokens() == nil {
		return nil
	}
	store := c.GuestRateLimit.Store
	if store == nil {
		store = middleware.NewMemoryGuestRateLimitStore()
	}
	return &handlers.ExtensionHandler{
		Pages: handlers.PageSupport{Renderer: esc.Renderer, RoutePrefix: c.RoutePrefix, UserID: c.UserIDFunc, Users: handlers.UserLookup{Name: c.UserName, Email: c.UserEmail}},
		Staff: func(r *http.Request) bool { return c.AgentCheck(r) || c.AdminCheck(r) },
		Login: c.RouteOverrides["login"].URI, Origin: c.Notifications.BaseURL, Version: escalated.Version,
		Tokens: esc.APITokens(), Owner: c.APITokenOwner, Quota: store,
	}
}

func mountExtensions(r ticketRoutes, h *handlers.ExtensionHandler) {
	if h == nil {
		return
	}
	r.Get("/api/meta", h.Meta)
	r.Post("/api/auth/exchange", h.Exchange)
	r.Post("/api/auth/revoke", h.Revoke)
	r.Get("/agent/connect-extension", h.Consent)
	r.Post("/agent/connect-extension/approve", h.Consent)
	r.Post("/agent/connect-extension/deny", h.Consent)
	r.Get("/agent/browser-extensions", h.Manage)
	r.Delete("/agent/browser-extensions/{id}", h.Manage)
}
