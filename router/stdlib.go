package router

import (
	"net/http"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/access"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/internal/mountpath"
	"github.com/escalated-dev/escalated-go/middleware"
	"github.com/escalated-dev/escalated-go/plugins"
	"github.com/escalated-dev/escalated-go/services"
)

// MountStdlib mounts all Escalated routes on a standard library ServeMux.
// Requires Go 1.22+ for method-based routing patterns.
//
// With Config.EnableWidget it also mounts the support widget under
// {RoutePrefix}/widget: embed.js, and every other widget route behind
// handlers.WidgetCORS (outside the ticket-access middleware).
func MountStdlib(mux *http.ServeMux, esc *escalated.Escalated) {
	inner := http.NewServeMux()
	// Per-client-IP limits on the unauthenticated guest endpoints, one
	// limiter (and store) for every guest surface on this mount.
	guestLimit := middleware.NewGuestRateLimiter(esc.Config.GuestRateLimit)
	ticketSvc := mountStdlib(inner, esc, guestLimit)
	prefix := esc.Config.RoutePrefix
	extensions := newExtensions(esc)
	mountExtensions(muxGroup{inner, prefix, func(h http.Handler) http.Handler { return h }}, extensions)
	// API tokens authenticate first, so ticket visibility is the token owner's.
	// escalated.plugins (active plugins' menus, slots and widgets) goes on
	// every page.
	// escalated.features / escalated.permissions on every page, and the route
	// permissions while roles & permissions is on (docs/access-control.md).
	// ziggy: the route list the pages' route() reads (docs/ui-pages.md).
	var routes http.Handler = inner
	// escalated.embed and escalated.navigation, only while the admin is
	// embedded (docs/embedding-admin.md).
	if esc.Embedding() {
		routes = esc.EmbedShareMiddleware(routes)
	}
	pages := esc.APITokenMiddleware(esc.AccessMiddleware(esc.TicketAccessMiddleware(esc.Plugins.ShareMiddleware(esc.RouteListMiddleware(routes)))))
	pages = extensions.Protect(pages)
	// While the admin is embedded the standalone admin URLs answer 404 and
	// redirects follow the move.
	if esc.Embedding() {
		pages = esc.EmbedRouting(pages)
	}
	// Outermost: an Inertia visit that ends in 403/404/419/429/500/503 gets
	// the Escalated/Error page (docs/ui-pages.md).
	if esc.Config.UIEnabled {
		pages = middleware.InertiaErrorPage(esc.Renderer, prefix, middleware.ErrorPageDebug(esc.Config.Debug))(pages)
	}
	// What the middleware and the links go by is the address as routed, not
	// the one the host's own router passes on (internal/mountpath).
	pages = mountedStdlib(prefix, pages)
	mux.Handle(prefix+"/", pages)
	if esc.Embedding() {
		// The admin under the embed prefix: the host's middleware, then the
		// mount above at the standalone admin path.
		base := esc.AdminBase()
		embeddedAdmin := mountedStdlib(base, esc.EmbeddedAdminHandler(pages))
		mux.Handle(base, embeddedAdmin)
		mux.Handle(base+"/", embeddedAdmin)
	}

	if esc.Config.EnableWidget {
		stack := newWidgetStack(esc, ticketSvc, guestLimit)
		widget := http.NewServeMux()
		for _, route := range stack.routes {
			widget.HandleFunc(route.method+" "+prefix+"/widget"+route.path, route.handler)
		}
		mux.HandleFunc("GET "+prefix+"/widget/embed.js", handlers.WidgetScript)
		mux.Handle(prefix+"/widget/", stack.wrap(widget))
	}
}

func mountedStdlib(prefix string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, mountpath.Stdlib(r, prefix))
	})
}

func mountStdlib(mux *http.ServeMux, esc *escalated.Escalated, guestLimit *middleware.GuestRateLimiter) *services.TicketService {
	cfg := esc.Config
	s := esc.Store
	rend := esc.Renderer

	// The ticket service fires lifecycle events to outbound webhooks and
	// event-driven Workflows (see Escalated.NewTicketService).
	ticketSvc := esc.NewTicketService()
	assignSvc := services.NewAssignmentService(s)
	assignSvc.Tickets = ticketSvc
	mergeH := &handlers.TicketMergeHandler{
		Merges: &services.TicketMergeService{DB: cfg.DB, Prefix: cfg.TablePrefix, Tickets: ticketSvc},
		Store:  s,
		UserID: cfg.UserIDFunc,
	}
	subjectSvc := services.NewTicketSubjectService(s, cfg.TicketSubjectTypes, cfg.TicketSubjectResolver)

	// The dispatcher is shared between the ticket service and the admin CRUD
	// handler.
	webhookDispatcher := ticketSvc.Webhooks

	apiH := handlers.NewAPIHandler(s, ticketSvc, rend, cfg.UserIDFunc)
	apiH.Subjects = subjectSvc
	apiH.CustomFields = customFieldService(esc)
	subjectH := handlers.NewTicketSubjectHandler(subjectSvc, ticketSvc)
	agentH := handlers.NewAgentHandler(s, ticketSvc, assignSvc, rend, cfg.UserIDFunc)
	customerH := handlers.NewCustomerHandler(s, ticketSvc, rend, cfg.UserIDFunc)
	adminH := handlers.NewAdminHandler(s, rend)
	// Audit log: admin changes are recorded and listed at /admin/audit-log.
	auditStore := &services.SQLAuditLogStore{DB: cfg.DB, Prefix: cfg.TablePrefix}
	adminH.Audit = services.NewAuditLogService(auditStore)
	adminH.UserID = cfg.UserIDFunc
	auditH := &handlers.AuditLogHandler{Store: auditStore, Renderer: rend, Users: cfg.UserDirectory}
	// Agent live-chat console (accept, message, end).
	chatRouting := services.NewChatRoutingService(s)
	chatRouting.AgentOnline = esc.ChatAgentOnline()
	chatSvc := services.NewChatSessionService(s, chatRouting, nil)
	chatSvc.Tickets = ticketSvc
	chatH := handlers.NewChatHandler(s, chatSvc, cfg.UserIDFunc)
	attachH := handlers.NewAttachmentHandler(s, cfg.RoutePrefix)
	attachH.AgentCheck = cfg.AgentCheck
	attachH.AdminCheck = cfg.AdminCheck
	attachH.UserID = cfg.UserIDFunc
	autoRunner := services.NewAutomationRunner(cfg.DB, nil, esc.Access)
	autoRunner.Tickets = ticketSvc
	autoH := handlers.NewAutomationHandler(cfg.DB, autoRunner)
	escSvc := services.NewEscalationService(cfg.DB, nil, esc.Access)
	escSvc.Tickets = ticketSvc
	escH := handlers.NewEscalationHandler(cfg.DB, escSvc)
	satH := handlers.NewSatisfactionHandler(cfg.DB)
	satH.UserID = cfg.UserIDFunc
	capH := handlers.NewCapacityHandler(cfg.DB)
	capH.Service.Prefix = cfg.TablePrefix
	linkH := handlers.NewTicketLinkHandler(cfg.DB)
	scH := handlers.NewSideConversationHandler(cfg.DB)
	authH := handlers.NewAuthHandler(cfg.APIAuth)
	guestH := handlers.NewGuestTicketHandler(s, ticketSvc)
	guestH.Access = esc.GuestAccess
	satH.GuestTicketID = esc.GuestAccess.ResolveTicketID
	guestVerifyH := &handlers.GuestVerificationHandler{Access: esc.GuestAccess, ClientIP: guestLimit.ClientIP, ChatEnabled: chatEnabled(esc)}
	mobileGuestH := newMobileGuestHandler(esc, ticketSvc)
	kbH := handlers.NewKBHandler(cfg.DB)
	kbGuard := kbPublicGuard(esc)
	retentionH := handlers.NewRetentionHandler(esc.Retention())
	macroSvc := services.NewMacroService(cfg.DB, nil, esc.Access)
	macroSvc.Tickets = ticketSvc
	macroH := handlers.NewMacroHandler(cfg.DB, macroSvc)
	cannedSvc := services.NewCannedResponseService(cfg.DB, nil)
	cannedSvc.Prefix = cfg.TablePrefix
	cannedH := handlers.NewCannedResponseHandler(cfg.DB, cannedSvc)
	configureStaffAPI(esc, apiH, macroSvc, cannedSvc)
	savedViewH := handlers.NewSavedViewHandler(s, cfg.UserIDFunc)
	articleSvc := services.NewArticleService(cfg.DB, nil)
	articleSvc.Prefix = cfg.TablePrefix
	articleH := handlers.NewArticleHandler(cfg.DB, articleSvc)
	webhookH := handlers.NewWebhookHandler(cfg.DB, webhookDispatcher)
	kbPages := &handlers.KBPages{DB: cfg.DB, Store: s}
	guestPages := &handlers.GuestPages{Store: s, Tickets: ticketSvc, Access: esc.GuestAccess, DB: cfg.DB, Prefix: cfg.TablePrefix}
	workflowH := handlers.NewWorkflowHandler(cfg.DB)
	userH := handlers.NewUserHandler(cfg.UserDirectory, rend, cfg.UserIDFunc)
	roleH := newRoleHandler(esc, userH)
	skillsH := handlers.NewSkillsHandler(cfg.DB, cfg.TablePrefix, rend, cfg.SkillAgentDirectory)
	reportH := handlers.NewReportHandler(cfg.DB, cfg.TablePrefix)
	wireUIPages(esc, agentH, customerH, adminH, uiPageDeps{
		subjects: subjectSvc, macros: macroSvc, canned: cannedSvc,
		escalations: escH, macroAdmin: macroH, cannedAdmin: cannedH, webhooks: webhookH,
		articles: articleH, kbPages: kbPages, guestPages: guestPages, workflows: workflowH, reports: reportH, automations: autoH, capacity: capH,
	})
	var newsletterH *handlers.NewsletterHandler
	if cfg.EnableNewsletters {
		newsletterH, _ = newNewsletterStack(esc)
	}

	prefix := cfg.RoutePrefix
	pluginH := &plugins.Handler{Host: esc.Plugins, Renderer: rend}

	// Active plugins' endpoints, admin only plus the endpoint's capability,
	// and their webhooks, which have no guard: the plugin authenticates the
	// sender (docs/plugins.md).
	mux.Handle(prefix+"/api/plugins/", middleware.RequireAdmin(cfg.AdminCheck)(http.HandlerFunc(pluginH.Endpoint)))
	mux.Handle(prefix+"/webhooks/plugins/", http.HandlerFunc(pluginH.Webhook))

	// Single sign-on (escalated.sso.*), 404 while SSO is off
	// (docs/access-control.md).
	ssoH := newSSOHandler(esc)
	aiH := newAIAssistHandler(esc)
	ssoGate := access.RequireFeature(esc.Features.SSO)
	mountSSO(muxGroup{mux: mux, prefix: prefix, mw: ssoGate}, ssoH)

	// Attachment downloads — always mounted. The handler authorizes each
	// download through the attachment's ticket (see AttachmentHandler).
	mux.HandleFunc("GET "+prefix+"/attachments/{id}/download", attachH.Download)

	// JSON API — always mounted. Tickets, departments and tags are agent-level,
	// like /agent: these routes list every ticket, return internal notes and
	// change status and priority. The auth, guest and knowledge-base routes
	// below stay public.
	apiMW := middleware.RequireAgentOrAdmin(cfg.AgentCheck, cfg.AdminCheck)
	// The MCP server (docs/mcp.md). Escalated.APITokenMiddleware guards it:
	// 404 while MCP is off, then the token, origin and rate limit checks.
	if mcpH := esc.MCPHandler(ticketSvc); mcpH != nil {
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
			mux.Handle(method+" "+prefix+"/api/mcp", mcpH)
		}
	}
	if cfg.APITokensEnabled {
		mountStaffAPI(muxGroup{mux, prefix + "/api", apiMW}, apiH)
	}
	mux.Handle("GET "+prefix+"/api/tickets", apiMW(http.HandlerFunc(apiH.ListTickets)))
	mux.Handle("POST "+prefix+"/api/tickets", apiMW(http.HandlerFunc(apiH.CreateTicket)))
	mux.Handle("GET "+prefix+"/api/tickets/{id}", apiMW(http.HandlerFunc(apiH.ShowTicket)))
	mux.Handle("PATCH "+prefix+"/api/tickets/{id}", apiMW(http.HandlerFunc(apiH.UpdateTicket)))
	mux.Handle("POST "+prefix+"/api/tickets/{id}/replies", apiMW(http.HandlerFunc(apiH.CreateReply)))
	mux.Handle("POST "+prefix+"/api/tickets/{id}/subjects", apiMW(http.HandlerFunc(subjectH.AttachSubject)))
	mux.Handle("DELETE "+prefix+"/api/tickets/{id}/subjects/{subject}", apiMW(http.HandlerFunc(subjectH.DetachSubject)))
	mux.Handle("GET "+prefix+"/api/departments", apiMW(http.HandlerFunc(apiH.ListDepartments)))
	mux.Handle("GET "+prefix+"/api/tags", apiMW(http.HandlerFunc(apiH.ListTags)))

	// Authentication — delegated to host-app callbacks (handlers.APIAuth).
	mux.HandleFunc("POST "+prefix+"/api/auth/login", authH.Login)
	mux.HandleFunc("POST "+prefix+"/api/auth/register", authH.Register)
	mux.HandleFunc("POST "+prefix+"/api/auth/logout", authH.Logout)
	mux.HandleFunc("POST "+prefix+"/api/auth/refresh", authH.Refresh)
	mux.HandleFunc("GET "+prefix+"/api/auth/me", authH.Me)
	mux.HandleFunc("PATCH "+prefix+"/api/auth/profile", authH.Profile)
	mux.HandleFunc("POST "+prefix+"/api/auth/validate", apiH.ValidateStaff(authH, cfg.APITokensEnabled))

	// The guest API and the mobile guest API, not mounted with
	// Config.GuestRoutes off.
	if cfg.GuestRoutesEnabled() {
		// Anonymous (guest) ticket submission + lookup by token.
		// Creating a ticket needs an email code from /api/guest/verification;
		// {token} is the expiring grant it returns (docs/guest-access.md).
		mux.Handle("POST "+prefix+"/api/guest/verification", guestLimit.Middleware(middleware.GuestTicketScope)(http.HandlerFunc(guestVerifyH.Request)))
		mux.Handle("POST "+prefix+"/api/guest/lookup", guestLimit.Middleware(middleware.GuestReplyScope)(http.HandlerFunc(guestVerifyH.Lookup)))
		mux.Handle("POST "+prefix+"/api/guest/tickets", guestLimit.Middleware(middleware.GuestTicketScope)(http.HandlerFunc(guestH.Create)))
		mux.Handle("GET "+prefix+"/api/guest/tickets/{token}", guestLimit.Middleware(middleware.GuestRequestScope)(http.HandlerFunc(guestH.Show)))
		mux.Handle("POST "+prefix+"/api/guest/tickets/{token}/replies", guestLimit.Middleware(middleware.GuestReplyScope)(http.HandlerFunc(guestH.Reply)))
		mux.Handle("POST "+prefix+"/api/guest/tickets/{token}/rate", guestLimit.Middleware(middleware.GuestReplyScope)(http.HandlerFunc(satH.GuestRate)))

		// The mobile guest API (docs/guest-access.md): the same handlers, grants
		// and per-IP budgets as the guest routes above, plus the general request
		// budget on every route.
		mobileGuest := func(scope middleware.GuestScope, h http.HandlerFunc) http.Handler {
			var next http.Handler = h
			if scope != "" {
				next = guestLimit.Middleware(scope)(next)
			}
			return handlers.GuestPrivacyHeaders(guestLimit.Middleware(middleware.GuestRequestScope)(next))
		}
		mux.Handle("POST "+prefix+"/api/mobile/guest/verification", mobileGuest(middleware.GuestTicketScope, guestVerifyH.Request))
		mux.Handle("POST "+prefix+"/api/mobile/guest/lookup", mobileGuest(middleware.GuestReplyScope, guestVerifyH.Lookup))
		mux.Handle("POST "+prefix+"/api/mobile/guest/tickets", mobileGuest(middleware.GuestTicketScope, mobileGuestH.Create))
		mux.Handle("GET "+prefix+"/api/mobile/guest/tickets/{token}", mobileGuest("", mobileGuestH.Show))
		mux.Handle("POST "+prefix+"/api/mobile/guest/tickets/{token}/replies", mobileGuest(middleware.GuestReplyScope, mobileGuestH.Reply))
	}

	// Public knowledge base (published only).
	mux.Handle("GET "+prefix+"/api/kb/articles", kbGuard(http.HandlerFunc(kbH.ListArticles)))
	mux.Handle("GET "+prefix+"/api/kb/categories", kbGuard(http.HandlerFunc(kbH.ListCategories)))
	mux.Handle("GET "+prefix+"/api/kb/articles/{slug}", kbGuard(http.HandlerFunc(kbH.ShowArticle)))

	if cfg.EnableNewsletters {
		mux.HandleFunc("GET "+prefix+"/n/o/{token}", newsletterH.OpenPixel)
		mux.HandleFunc("GET "+prefix+"/n/c/{token}", newsletterH.Click)
		mux.HandleFunc("GET "+prefix+"/n/u/{token}", newsletterH.UnsubscribeShow)
		mux.HandleFunc("POST "+prefix+"/n/u/{token}", newsletterH.UnsubscribeStore)
		mux.HandleFunc("GET "+prefix+"/n/v/{token}", newsletterH.ViewInBrowser)
		mux.HandleFunc("POST "+prefix+"/webhooks/newsletter/postmark", newsletterH.WebhookPostmark)
		mux.HandleFunc("POST "+prefix+"/webhooks/newsletter/mailgun", newsletterH.WebhookMailgun)
		mux.HandleFunc("POST "+prefix+"/webhooks/newsletter/ses", newsletterH.WebhookSES)
		mux.HandleFunc("POST "+prefix+"/webhooks/newsletter/sendgrid", newsletterH.WebhookSendgrid)
	}

	if cfg.UIEnabled {
		// Customer routes — a signed-in user only. Show and Reply are further
		// limited to the ticket's requester in the handler.
		userMW := middleware.RequireUser(cfg.UserIDFunc)
		// The customer is on the site, for the agent pages' presence. The
		// host's own guards (Config.CustomerMiddleware) run last.
		customerMW := func(h http.Handler) http.Handler {
			return userMW(esc.CustomerPresenceMiddleware(cfg.CustomerRoutes(h)))
		}
		mux.Handle("GET "+prefix+"/tickets", customerMW(http.HandlerFunc(customerH.Index)))
		mux.Handle("POST "+prefix+"/tickets", customerMW(http.HandlerFunc(customerH.Create)))
		mux.Handle("GET "+prefix+"/tickets/create", customerMW(http.HandlerFunc(customerH.CreateForm)))
		mux.Handle("GET "+prefix+"/tickets/{id}", customerMW(http.HandlerFunc(customerH.Show)))
		mux.Handle("POST "+prefix+"/tickets/{id}/replies", customerMW(http.HandlerFunc(customerH.Reply)))
		mux.Handle("POST "+prefix+"/tickets/{id}/rate", customerMW(http.HandlerFunc(customerH.Rate)))
		mux.Handle("POST "+prefix+"/tickets/{id}/reply", customerMW(http.HandlerFunc(customerH.Reply)))
		mux.Handle("POST "+prefix+"/tickets/{id}/close", customerMW(http.HandlerFunc(customerH.Close)))
		mux.Handle("POST "+prefix+"/tickets/{id}/reopen", customerMW(http.HandlerFunc(customerH.Reopen)))

		// The guest ticket pages (escalated.guest.tickets.*) on the verified
		// guest flow, behind the guest rate limits. Not mounted with
		// Config.GuestRoutes off.
		if cfg.GuestRoutesEnabled() {
			mux.HandleFunc("GET "+prefix+"/guest/create", guestPages.Create)
			mux.Handle("POST "+prefix+"/guest", guestLimit.Middleware(middleware.GuestTicketScope)(http.HandlerFunc(guestPages.Submit)))
			mux.Handle("GET "+prefix+"/guest/{token}", guestLimit.Middleware(middleware.GuestRequestScope)(http.HandlerFunc(guestPages.Show)))
			mux.Handle("POST "+prefix+"/guest/{token}/reply", guestLimit.Middleware(middleware.GuestReplyScope)(http.HandlerFunc(guestPages.Reply)))
			mux.Handle("POST "+prefix+"/guest/{token}/rate", guestLimit.Middleware(middleware.GuestReplyScope)(http.HandlerFunc(guestPages.Rate)))
		}

		// The knowledge base reader pages (escalated.customer.kb.*), behind the
		// knowledge base enabled and public settings. The host's own guards
		// (Config.CustomerMiddleware) run last.
		kbPage := func(h http.HandlerFunc) http.Handler { return kbGuard(cfg.CustomerRoutes(h)) }
		mux.Handle("GET "+prefix+"/kb", kbPage(kbPages.Index))
		mux.Handle("GET "+prefix+"/kb/{slug}", kbPage(kbPages.Article))
		mux.Handle("POST "+prefix+"/kb/{slug}/feedback", kbPage(kbPages.Feedback))

		// Two-factor: the enrolment screen for every staff user and the
		// challenge for any signed-in user, 404 while two-factor is off
		// (docs/access-control.md).
		twoFactorH := newTwoFactorHandler(esc)
		twoFactorGate := access.RequireFeature(esc.Features.TwoFactor)
		staffMW := middleware.RequireAgentOrAdmin(cfg.AgentCheck, cfg.AdminCheck)
		mountTwoFactor(muxGroup{mux: mux, prefix: prefix, mw: func(h http.Handler) http.Handler { return twoFactorGate(staffMW(h)) }}, twoFactorH)
		mountTwoFactorChallenge(muxGroup{mux: mux, prefix: prefix, mw: func(h http.Handler) http.Handler { return twoFactorGate(userMW(h)) }}, twoFactorH)

		// Agent routes (wrapped with agent middleware)
		agentMW := middleware.RequireAgent(cfg.AgentCheck)
		// The dashboard answers at {prefix}/agent, the path its route name
		// (escalated.agent.dashboard) gives, and at {prefix}/agent/. Both are
		// exact patterns: a subtree pattern would answer /agent with a
		// redirect to /agent/ (a loop behind a host router that trims
		// trailing slashes) and serve the dashboard for any unknown GET under
		// /agent/.
		agentDashboard := agentMW(http.HandlerFunc(agentH.Dashboard))
		mux.Handle("GET "+prefix+"/agent", agentDashboard)
		mux.Handle("GET "+prefix+"/agent/{$}", agentDashboard)
		mux.Handle("GET "+prefix+"/agent/tickets", agentMW(http.HandlerFunc(agentH.ListTickets)))
		mux.Handle("GET "+prefix+"/agent/tickets/{id}", agentMW(http.HandlerFunc(agentH.ShowTicket)))
		mux.Handle("POST "+prefix+"/agent/tickets/{id}/replies", agentMW(http.HandlerFunc(agentH.Reply)))
		mux.Handle("POST "+prefix+"/agent/tickets/bulk", agentMW(http.HandlerFunc(agentH.Bulk)))
		// The agent panel's data (ADR 2026-11-05-agent-panel-data).
		panelH := agentPanelHandler(esc)
		mux.Handle("PUT "+prefix+"/agent/status", agentMW(http.HandlerFunc(panelH.Status)))
		mux.Handle("POST "+prefix+"/agent/status", agentMW(http.HandlerFunc(panelH.Status)))
		mux.Handle("GET "+prefix+"/agent/kb/search", agentMW(http.HandlerFunc(panelH.KBSearch)))
		// Connect an AI assistant (MCP); 404 while MCP is off.
		mcpPages := newMCPPages(esc)
		mountMCPAgent(muxGroup{mux, prefix + "/agent", agentMW}, mcpPages)
		mux.Handle("GET "+prefix+"/agent/notifications", agentMW(http.HandlerFunc(panelH.Notifications)))
		mux.Handle("POST "+prefix+"/agent/notifications/read-all", agentMW(http.HandlerFunc(panelH.ReadAllNotifications)))
		mux.Handle("POST "+prefix+"/agent/notifications/{id}/read", agentMW(http.HandlerFunc(panelH.ReadNotification)))
		mux.Handle("POST "+prefix+"/agent/tickets/{id}/read", agentMW(http.HandlerFunc(agentH.MarkRead)))
		mux.Handle("POST "+prefix+"/agent/tickets/{id}/unread", agentMW(http.HandlerFunc(agentH.MarkUnread)))
		agentTickets := muxGroup{mux: mux, prefix: prefix + "/agent/tickets", mw: agentMW}
		mountTicketWrites(agentTickets, agentH)
		mountTicketPanels(agentTickets, s, subjectH, linkH, scH)

		// Macros (agent-applied one-click bundles).
		mux.Handle("GET "+prefix+"/agent/macros", agentMW(http.HandlerFunc(macroH.AgentList)))
		mux.Handle("POST "+prefix+"/agent/tickets/{ticketId}/macros/{macroId}/apply", agentMW(http.HandlerFunc(macroH.AgentApply)))

		// Canned responses visible to this agent (shared + own).
		mux.Handle("GET "+prefix+"/agent/canned-responses", agentMW(http.HandlerFunc(cannedH.AgentList)))

		// AI assist (docs/ai-assist.md), 404 while it is off.
		mountAIAssistAgent(muxGroup{mux: mux, prefix: prefix + "/agent", mw: agentMW}, aiH)

		// Live chat console: {id} is the chat ticket's id.
		mux.Handle("GET "+prefix+"/agent/chat/sessions", agentMW(http.HandlerFunc(chatH.ListSessions)))
		mux.Handle("POST "+prefix+"/agent/chat/sessions/{id}/accept", agentMW(http.HandlerFunc(chatH.AcceptSession)))
		mux.Handle("POST "+prefix+"/agent/chat/sessions/{id}/message", agentMW(http.HandlerFunc(chatH.SendMessage)))
		mux.Handle("POST "+prefix+"/agent/chat/sessions/{id}/end", agentMW(http.HandlerFunc(chatH.EndSession)))
		mux.Handle("POST "+prefix+"/agent/chat/sessions/{id}/transfer", agentMW(http.HandlerFunc(chatH.TransferSession)))
		// escalated.admin.chat.end: {session} is the chat session id.
		mux.Handle("POST "+prefix+"/agent/chat/{session}/end", agentMW(http.HandlerFunc(chatH.EndChat)))
		// escalated.admin.chat.transfer: {session} is the chat session id.
		mux.Handle("POST "+prefix+"/agent/chat/{session}/transfer", agentMW(http.HandlerFunc(chatH.TransferChat)))

		// Admin routes (wrapped with admin middleware)
		adminMW := middleware.RequireAdmin(cfg.AdminCheck)
		if esc.Embedding() {
			adminMW = esc.AdminGate(adminMW)
		}
		// Admin > Plugins, the plugin lifecycle routes and the pages active
		// plugins declare (escalated.admin.plugins.*,
		// escalated.plugin.{slug}.page.*).
		mux.Handle(prefix+"/admin/plugins", adminMW(http.HandlerFunc(pluginH.Admin)))
		mux.Handle(prefix+"/admin/plugins/", adminMW(http.HandlerFunc(pluginH.Admin)))
		mux.Handle("GET "+prefix+"/admin/departments", adminMW(http.HandlerFunc(adminH.ListDepartments)))
		mux.Handle("POST "+prefix+"/admin/departments", adminMW(http.HandlerFunc(adminH.CreateDepartment)))
		mux.Handle("PATCH "+prefix+"/admin/departments/{id}", adminMW(http.HandlerFunc(adminH.UpdateDepartment)))
		mux.Handle("PUT "+prefix+"/admin/departments/{id}", adminMW(http.HandlerFunc(adminH.UpdateDepartment)))
		mux.Handle("GET "+prefix+"/admin/departments/create", adminMW(http.HandlerFunc(adminH.CreateDepartmentForm)))
		mux.Handle("GET "+prefix+"/admin/departments/{id}/edit", adminMW(http.HandlerFunc(adminH.EditDepartmentForm)))
		mux.Handle("DELETE "+prefix+"/admin/departments/{id}", adminMW(http.HandlerFunc(adminH.DeleteDepartment)))
		mux.Handle("GET "+prefix+"/admin/tags", adminMW(http.HandlerFunc(adminH.ListTags)))
		mux.Handle("POST "+prefix+"/admin/tags", adminMW(http.HandlerFunc(adminH.CreateTag)))
		mux.Handle("DELETE "+prefix+"/admin/tags/{id}", adminMW(http.HandlerFunc(adminH.DeleteTag)))
		mux.Handle("PUT "+prefix+"/admin/tags/{id}", adminMW(http.HandlerFunc(adminH.UpdateTag)))
		mux.Handle("PATCH "+prefix+"/admin/tags/{id}", adminMW(http.HandlerFunc(adminH.UpdateTag)))
		// The composer's @mention picker (Laravel AgentSearchController).
		mux.Handle("GET "+prefix+"/admin/agents/search", adminMW(http.HandlerFunc(agentPanelHandler(esc).AgentSearch)))
		// Ticket merge (Laravel TicketMergeController).
		mux.Handle("GET "+prefix+"/admin/tickets/merge-search", adminMW(http.HandlerFunc(mergeH.Search)))
		mux.Handle("POST "+prefix+"/admin/tickets/{id}/merge", adminMW(http.HandlerFunc(mergeH.Merge)))
		// The admin ticket pages and their writes (escalated.admin.tickets.*).
		mux.Handle("GET "+prefix+"/admin/tickets", adminMW(http.HandlerFunc(agentH.AdminListTickets)))
		mux.Handle("POST "+prefix+"/admin/tickets/bulk", adminMW(http.HandlerFunc(agentH.Bulk)))
		mux.Handle("GET "+prefix+"/admin/tickets/{id}", adminMW(http.HandlerFunc(agentH.ShowTicket)))
		mux.Handle("POST "+prefix+"/admin/tickets/{id}/split", adminMW(http.HandlerFunc(agentH.Split)))
		adminTickets := muxGroup{mux: mux, prefix: prefix + "/admin/tickets", mw: adminMW}
		mountTicketWrites(adminTickets, agentH)
		mountTicketPanels(adminTickets, s, subjectH, linkH, scH)
		mux.Handle("GET "+prefix+"/admin/sla-policies", adminMW(http.HandlerFunc(adminH.ListSLAPolicies)))
		mux.Handle("POST "+prefix+"/admin/sla-policies", adminMW(http.HandlerFunc(adminH.CreateSLAPolicy)))
		mux.Handle("GET "+prefix+"/admin/sla-policies/create", adminMW(http.HandlerFunc(adminH.CreateSLAPolicyForm)))
		mux.Handle("GET "+prefix+"/admin/sla-policies/{id}/edit", adminMW(http.HandlerFunc(adminH.EditSLAPolicyForm)))
		mux.Handle("PUT "+prefix+"/admin/sla-policies/{id}", adminMW(http.HandlerFunc(adminH.UpdateSLAPolicy)))
		mux.Handle("PATCH "+prefix+"/admin/sla-policies/{id}", adminMW(http.HandlerFunc(adminH.UpdateSLAPolicy)))
		mux.Handle("DELETE "+prefix+"/admin/sla-policies/{id}", adminMW(http.HandlerFunc(adminH.DeleteSLAPolicy)))
		// Business hours and holidays (escalated.admin.business-hours.*).
		mux.Handle("GET "+prefix+"/admin/business-hours", adminMW(http.HandlerFunc(adminH.ListBusinessHours)))
		mux.Handle("POST "+prefix+"/admin/business-hours", adminMW(http.HandlerFunc(adminH.StoreBusinessHours)))
		mux.Handle("GET "+prefix+"/admin/business-hours/create", adminMW(http.HandlerFunc(adminH.CreateBusinessHoursForm)))
		mux.Handle("GET "+prefix+"/admin/business-hours/{id}/edit", adminMW(http.HandlerFunc(adminH.EditBusinessHoursForm)))
		mux.Handle("PUT "+prefix+"/admin/business-hours/{id}", adminMW(http.HandlerFunc(adminH.UpdateBusinessHours)))
		mux.Handle("PATCH "+prefix+"/admin/business-hours/{id}", adminMW(http.HandlerFunc(adminH.UpdateBusinessHours)))
		mux.Handle("DELETE "+prefix+"/admin/business-hours/{id}", adminMW(http.HandlerFunc(adminH.DeleteBusinessHours)))

		// Custom fields (escalated.admin.custom-fields.*) and custom objects
		// with their records (escalated.admin.custom-objects.*).
		mux.Handle("GET "+prefix+"/admin/custom-fields", adminMW(http.HandlerFunc(adminH.ListCustomFields)))
		mux.Handle("POST "+prefix+"/admin/custom-fields", adminMW(http.HandlerFunc(adminH.StoreCustomField)))
		mux.Handle("GET "+prefix+"/admin/custom-fields/create", adminMW(http.HandlerFunc(adminH.CreateCustomFieldForm)))
		mux.Handle("POST "+prefix+"/admin/custom-fields/reorder", adminMW(http.HandlerFunc(adminH.ReorderCustomFields)))
		mux.Handle("GET "+prefix+"/admin/custom-fields/{id}/edit", adminMW(http.HandlerFunc(adminH.EditCustomFieldForm)))
		mux.Handle("PUT "+prefix+"/admin/custom-fields/{id}", adminMW(http.HandlerFunc(adminH.UpdateCustomField)))
		mux.Handle("PATCH "+prefix+"/admin/custom-fields/{id}", adminMW(http.HandlerFunc(adminH.UpdateCustomField)))
		mux.Handle("DELETE "+prefix+"/admin/custom-fields/{id}", adminMW(http.HandlerFunc(adminH.DeleteCustomField)))
		mux.Handle("GET "+prefix+"/admin/custom-objects", adminMW(http.HandlerFunc(adminH.ListCustomObjects)))
		mux.Handle("POST "+prefix+"/admin/custom-objects", adminMW(http.HandlerFunc(adminH.StoreCustomObject)))
		mux.Handle("GET "+prefix+"/admin/custom-objects/create", adminMW(http.HandlerFunc(adminH.CreateCustomObjectForm)))
		mux.Handle("GET "+prefix+"/admin/custom-objects/{id}/edit", adminMW(http.HandlerFunc(adminH.EditCustomObjectForm)))
		mux.Handle("PUT "+prefix+"/admin/custom-objects/{id}", adminMW(http.HandlerFunc(adminH.UpdateCustomObject)))
		mux.Handle("PATCH "+prefix+"/admin/custom-objects/{id}", adminMW(http.HandlerFunc(adminH.UpdateCustomObject)))
		mux.Handle("DELETE "+prefix+"/admin/custom-objects/{id}", adminMW(http.HandlerFunc(adminH.DeleteCustomObject)))
		mux.Handle("GET "+prefix+"/admin/custom-objects/{id}/records", adminMW(http.HandlerFunc(adminH.CustomObjectRecords)))
		mux.Handle("POST "+prefix+"/admin/custom-objects/{id}/records", adminMW(http.HandlerFunc(adminH.StoreCustomObjectRecord)))
		mux.Handle("PUT "+prefix+"/admin/custom-objects/{id}/records/{record}", adminMW(http.HandlerFunc(adminH.UpdateCustomObjectRecord)))
		mux.Handle("PATCH "+prefix+"/admin/custom-objects/{id}/records/{record}", adminMW(http.HandlerFunc(adminH.UpdateCustomObjectRecord)))
		mux.Handle("DELETE "+prefix+"/admin/custom-objects/{id}/records/{record}", adminMW(http.HandlerFunc(adminH.DeleteCustomObjectRecord)))

		// Custom ticket statuses (escalated.admin.statuses.*).
		mux.Handle("GET "+prefix+"/admin/statuses", adminMW(http.HandlerFunc(adminH.ListStatuses)))
		mux.Handle("POST "+prefix+"/admin/statuses", adminMW(http.HandlerFunc(adminH.StoreStatus)))
		mux.Handle("GET "+prefix+"/admin/statuses/create", adminMW(http.HandlerFunc(adminH.CreateStatusForm)))
		mux.Handle("GET "+prefix+"/admin/statuses/{id}/edit", adminMW(http.HandlerFunc(adminH.EditStatusForm)))
		mux.Handle("PUT "+prefix+"/admin/statuses/{id}", adminMW(http.HandlerFunc(adminH.UpdateStatus)))
		mux.Handle("PATCH "+prefix+"/admin/statuses/{id}", adminMW(http.HandlerFunc(adminH.UpdateStatus)))
		mux.Handle("DELETE "+prefix+"/admin/statuses/{id}", adminMW(http.HandlerFunc(adminH.DeleteStatus)))

		// Import wizard (escalated.admin.import.*, Laravel's paths).
		importH := newImportHandler(esc)
		mux.Handle("GET "+prefix+"/admin/import", adminMW(http.HandlerFunc(importH.Index)))
		mux.Handle("GET "+prefix+"/admin/import/{a}/{b}", adminMW(http.HandlerFunc(importH.Get)))
		mux.Handle("POST "+prefix+"/admin/import/{a}/{b}", adminMW(http.HandlerFunc(importH.Post)))
		mux.Handle("POST "+prefix+"/admin/data-retention/purge", adminMW(http.HandlerFunc(retentionH.Purge)))

		// Event-driven admin Workflows (fire on ticket lifecycle events).
		mux.Handle("GET "+prefix+"/admin/workflows", adminMW(http.HandlerFunc(workflowH.List)))
		mux.Handle("GET "+prefix+"/admin/workflows/create", adminMW(http.HandlerFunc(workflowH.CreateForm)))
		mux.Handle("GET "+prefix+"/admin/workflows/logs", adminMW(http.HandlerFunc(workflowH.LogsPage)))
		mux.Handle("POST "+prefix+"/admin/workflows", adminMW(http.HandlerFunc(workflowH.Create)))
		mux.Handle("POST "+prefix+"/admin/workflows/reorder", adminMW(http.HandlerFunc(workflowH.Reorder)))
		mux.Handle("GET "+prefix+"/admin/workflows/{id}", adminMW(http.HandlerFunc(workflowH.Edit)))
		mux.Handle("PUT "+prefix+"/admin/workflows/{id}", adminMW(http.HandlerFunc(workflowH.Update)))
		mux.Handle("POST "+prefix+"/admin/workflows/{id}/toggle", adminMW(http.HandlerFunc(workflowH.Toggle)))
		mux.Handle("PATCH "+prefix+"/admin/workflows/{id}", adminMW(http.HandlerFunc(workflowH.Update)))
		mux.Handle("DELETE "+prefix+"/admin/workflows/{id}", adminMW(http.HandlerFunc(workflowH.Delete)))
		mux.Handle("GET "+prefix+"/admin/workflows/{id}/logs", adminMW(http.HandlerFunc(workflowH.Logs)))

		// Time-based admin Automations.
		mux.Handle("GET "+prefix+"/admin/automations", adminMW(http.HandlerFunc(autoH.List)))
		mux.Handle("POST "+prefix+"/admin/automations", adminMW(http.HandlerFunc(autoH.Create)))
		mux.Handle("PATCH "+prefix+"/admin/automations/{id}", adminMW(http.HandlerFunc(autoH.Update)))
		mux.Handle("PUT "+prefix+"/admin/automations/{id}", adminMW(http.HandlerFunc(autoH.Update)))
		mux.Handle("GET "+prefix+"/admin/automations/create", adminMW(http.HandlerFunc(autoH.CreateForm)))
		mux.Handle("GET "+prefix+"/admin/automations/{id}/edit", adminMW(http.HandlerFunc(autoH.EditForm)))
		mux.Handle("DELETE "+prefix+"/admin/automations/{id}", adminMW(http.HandlerFunc(autoH.Delete)))
		mux.Handle("POST "+prefix+"/admin/automations/run", adminMW(http.HandlerFunc(autoH.Run)))

		// Time-based admin Escalation rules.
		mux.Handle("GET "+prefix+"/admin/escalation-rules", adminMW(http.HandlerFunc(escH.List)))
		mux.Handle("POST "+prefix+"/admin/escalation-rules", adminMW(http.HandlerFunc(escH.Create)))
		mux.Handle("PATCH "+prefix+"/admin/escalation-rules/{id}", adminMW(http.HandlerFunc(escH.Update)))
		mux.Handle("PUT "+prefix+"/admin/escalation-rules/{id}", adminMW(http.HandlerFunc(escH.Update)))
		mux.Handle("GET "+prefix+"/admin/escalation-rules/create", adminMW(http.HandlerFunc(escH.CreateForm)))
		mux.Handle("GET "+prefix+"/admin/escalation-rules/{id}/edit", adminMW(http.HandlerFunc(escH.EditForm)))
		mux.Handle("DELETE "+prefix+"/admin/escalation-rules/{id}", adminMW(http.HandlerFunc(escH.Delete)))
		mux.Handle("POST "+prefix+"/admin/escalation-rules/run", adminMW(http.HandlerFunc(escH.Run)))

		// Per-agent ticket capacity (load-aware assignment).
		mux.Handle("GET "+prefix+"/admin/capacity", adminMW(http.HandlerFunc(capH.List)))
		mux.Handle("PATCH "+prefix+"/admin/capacity/{id}", adminMW(http.HandlerFunc(capH.Update)))
		mux.Handle("PUT "+prefix+"/admin/capacity/{id}", adminMW(http.HandlerFunc(capH.Update)))

		// Macros admin CRUD.
		mux.Handle("GET "+prefix+"/admin/macros", adminMW(http.HandlerFunc(macroH.AdminList)))
		mux.Handle("POST "+prefix+"/admin/macros", adminMW(http.HandlerFunc(macroH.Create)))
		mux.Handle("PATCH "+prefix+"/admin/macros/{id}", adminMW(http.HandlerFunc(macroH.Update)))
		mux.Handle("PUT "+prefix+"/admin/macros/{id}", adminMW(http.HandlerFunc(macroH.Update)))
		mux.Handle("DELETE "+prefix+"/admin/macros/{id}", adminMW(http.HandlerFunc(macroH.Delete)))

		// Canned responses admin CRUD.
		mux.Handle("GET "+prefix+"/admin/canned-responses", adminMW(http.HandlerFunc(cannedH.AdminList)))
		mux.Handle("POST "+prefix+"/admin/canned-responses", adminMW(http.HandlerFunc(cannedH.Create)))
		mux.Handle("PATCH "+prefix+"/admin/canned-responses/{id}", adminMW(http.HandlerFunc(cannedH.Update)))
		mux.Handle("PUT "+prefix+"/admin/canned-responses/{id}", adminMW(http.HandlerFunc(cannedH.Update)))
		mux.Handle("DELETE "+prefix+"/admin/canned-responses/{id}", adminMW(http.HandlerFunc(cannedH.Delete)))

		// Saved views (laravel Admin\SavedViewController).
		mux.Handle("GET "+prefix+"/admin/saved-views", adminMW(http.HandlerFunc(savedViewH.List)))
		mux.Handle("POST "+prefix+"/admin/saved-views", adminMW(http.HandlerFunc(savedViewH.Create)))
		mux.Handle("POST "+prefix+"/admin/saved-views/reorder", adminMW(http.HandlerFunc(savedViewH.Reorder)))
		mux.Handle("PUT "+prefix+"/admin/saved-views/{id}", adminMW(http.HandlerFunc(savedViewH.Update)))
		mux.Handle("PATCH "+prefix+"/admin/saved-views/{id}", adminMW(http.HandlerFunc(savedViewH.Update)))
		mux.Handle("DELETE "+prefix+"/admin/saved-views/{id}", adminMW(http.HandlerFunc(savedViewH.Delete)))

		// Knowledge-base authoring admin CRUD (articles + categories). The
		// public read path is /api/kb/... (published only); this is the admin
		// authoring counterpart.
		mux.Handle("GET "+prefix+"/admin/kb-articles", adminMW(http.HandlerFunc(articleH.AdminList)))
		mux.Handle("GET "+prefix+"/admin/kb-articles/create", adminMW(http.HandlerFunc(articleH.CreateForm)))
		mux.Handle("POST "+prefix+"/admin/kb-articles", adminMW(http.HandlerFunc(articleH.Create)))
		mux.Handle("GET "+prefix+"/admin/kb-articles/{id}/edit", adminMW(http.HandlerFunc(articleH.EditForm)))
		mux.Handle("PUT "+prefix+"/admin/kb-articles/{id}", adminMW(http.HandlerFunc(articleH.Update)))
		mux.Handle("PATCH "+prefix+"/admin/kb-articles/{id}", adminMW(http.HandlerFunc(articleH.Update)))
		mux.Handle("DELETE "+prefix+"/admin/kb-articles/{id}", adminMW(http.HandlerFunc(articleH.Delete)))
		mux.Handle("GET "+prefix+"/admin/kb-categories", adminMW(http.HandlerFunc(articleH.ListCategories)))
		mux.Handle("POST "+prefix+"/admin/kb-categories", adminMW(http.HandlerFunc(articleH.CreateCategory)))
		mux.Handle("PUT "+prefix+"/admin/kb-categories/{id}", adminMW(http.HandlerFunc(articleH.UpdateCategory)))
		mux.Handle("PATCH "+prefix+"/admin/kb-categories/{id}", adminMW(http.HandlerFunc(articleH.UpdateCategory)))
		mux.Handle("DELETE "+prefix+"/admin/kb-categories/{id}", adminMW(http.HandlerFunc(articleH.DeleteCategory)))
		mux.Handle("GET "+prefix+"/admin/kb/articles", adminMW(http.HandlerFunc(articleH.AdminList)))
		mux.Handle("POST "+prefix+"/admin/kb/articles", adminMW(http.HandlerFunc(articleH.Create)))
		mux.Handle("GET "+prefix+"/admin/kb/articles/{id}", adminMW(http.HandlerFunc(articleH.Show)))
		mux.Handle("PATCH "+prefix+"/admin/kb/articles/{id}", adminMW(http.HandlerFunc(articleH.Update)))
		mux.Handle("DELETE "+prefix+"/admin/kb/articles/{id}", adminMW(http.HandlerFunc(articleH.Delete)))
		mux.Handle("GET "+prefix+"/admin/kb/categories", adminMW(http.HandlerFunc(articleH.ListCategories)))
		mux.Handle("POST "+prefix+"/admin/kb/categories", adminMW(http.HandlerFunc(articleH.CreateCategory)))
		mux.Handle("PATCH "+prefix+"/admin/kb/categories/{id}", adminMW(http.HandlerFunc(articleH.UpdateCategory)))
		mux.Handle("DELETE "+prefix+"/admin/kb/categories/{id}", adminMW(http.HandlerFunc(articleH.DeleteCategory)))

		// Outbound webhooks admin CRUD + per-delivery retry.
		// API tokens (escalated.admin.api-tokens.*).
		if tokenH := newAPITokenHandler(esc); tokenH != nil {
			mux.Handle("GET "+prefix+"/admin/api-tokens", adminMW(http.HandlerFunc(tokenH.Index)))
			mux.Handle("POST "+prefix+"/admin/api-tokens", adminMW(http.HandlerFunc(tokenH.Store)))
			mux.Handle("PATCH "+prefix+"/admin/api-tokens/{id}", adminMW(http.HandlerFunc(tokenH.Update)))
			mux.Handle("PUT "+prefix+"/admin/api-tokens/{id}", adminMW(http.HandlerFunc(tokenH.Update)))
			mux.Handle("DELETE "+prefix+"/admin/api-tokens/{id}", adminMW(http.HandlerFunc(tokenH.Destroy)))
		}

		mux.Handle("GET "+prefix+"/admin/webhooks", adminMW(http.HandlerFunc(webhookH.List)))
		mux.Handle("POST "+prefix+"/admin/webhooks", adminMW(http.HandlerFunc(webhookH.Create)))
		mux.Handle("PATCH "+prefix+"/admin/webhooks/{id}", adminMW(http.HandlerFunc(webhookH.Update)))
		mux.Handle("PUT "+prefix+"/admin/webhooks/{id}", adminMW(http.HandlerFunc(webhookH.Update)))
		mux.Handle("GET "+prefix+"/admin/webhooks/create", adminMW(http.HandlerFunc(webhookH.CreateForm)))
		mux.Handle("GET "+prefix+"/admin/webhooks/{id}/edit", adminMW(http.HandlerFunc(webhookH.EditForm)))
		mux.Handle("DELETE "+prefix+"/admin/webhooks/{id}", adminMW(http.HandlerFunc(webhookH.Delete)))
		mux.Handle("GET "+prefix+"/admin/webhooks/{id}/deliveries", adminMW(http.HandlerFunc(webhookH.Deliveries)))
		mux.Handle("POST "+prefix+"/admin/webhooks/deliveries/{id}/retry", adminMW(http.HandlerFunc(webhookH.Retry)))

		// Skills admin (explicit routing + agent proficiency). Register
		// /skills/new before /skills/{id}/… so "new" is not parsed as an id.
		mux.Handle("GET "+prefix+"/admin/skills", adminMW(http.HandlerFunc(skillsH.ListSkills)))
		mux.Handle("GET "+prefix+"/admin/skills/new", adminMW(http.HandlerFunc(skillsH.NewSkillForm)))
		mux.Handle("POST "+prefix+"/admin/skills", adminMW(http.HandlerFunc(skillsH.StoreSkill)))
		mux.Handle("GET "+prefix+"/admin/skills/{id}/edit", adminMW(http.HandlerFunc(skillsH.EditSkill)))
		mux.Handle("PUT "+prefix+"/admin/skills/{id}", adminMW(http.HandlerFunc(skillsH.UpdateSkill)))
		mux.Handle("PATCH "+prefix+"/admin/skills/{id}", adminMW(http.HandlerFunc(skillsH.UpdateSkill)))
		mux.Handle("DELETE "+prefix+"/admin/skills/{id}", adminMW(http.HandlerFunc(skillsH.DestroySkill)))

		// Reporting analytics (read-only). Exposes the reporting service as
		// per-report JSON endpoints; ?days defaults to 30. Mirrors the Laravel
		// reference ReportController surface.
		mux.Handle("GET "+prefix+"/admin/reports", adminMW(http.HandlerFunc(reportH.Index)))
		mux.Handle("GET "+prefix+"/admin/reports/first-response-time", adminMW(http.HandlerFunc(reportH.FirstResponseTime)))
		mux.Handle("GET "+prefix+"/admin/reports/resolution-time", adminMW(http.HandlerFunc(reportH.ResolutionTime)))
		mux.Handle("GET "+prefix+"/admin/reports/agent-ranking", adminMW(http.HandlerFunc(reportH.AgentRanking)))
		mux.Handle("GET "+prefix+"/admin/reports/sla", adminMW(http.HandlerFunc(reportH.SLA)))
		mux.Handle("GET "+prefix+"/admin/reports/csat", adminMW(http.HandlerFunc(reportH.CSAT)))
		mux.Handle("GET "+prefix+"/admin/reports/period-comparison", adminMW(http.HandlerFunc(reportH.PeriodComparison)))
		mux.Handle("GET "+prefix+"/admin/reports/dashboard", adminMW(http.HandlerFunc(reportH.DashboardPage)))
		mux.Handle("GET "+prefix+"/admin/reports/agents", adminMW(http.HandlerFunc(reportH.AgentsPage)))
		mux.Handle("GET "+prefix+"/admin/reports/sla-trends", adminMW(http.HandlerFunc(reportH.SLATrendsPage)))
		mux.Handle("GET "+prefix+"/admin/reports/frt", adminMW(http.HandlerFunc(reportH.ResponseTimesPage)))
		mux.Handle("GET "+prefix+"/admin/reports/response-times", adminMW(http.HandlerFunc(reportH.ResponseTimesPage)))
		mux.Handle("GET "+prefix+"/admin/reports/resolution", adminMW(http.HandlerFunc(reportH.ResolutionTimesPage)))
		mux.Handle("GET "+prefix+"/admin/reports/resolution-times", adminMW(http.HandlerFunc(reportH.ResolutionTimesPage)))
		mux.Handle("GET "+prefix+"/admin/reports/cohorts", adminMW(http.HandlerFunc(reportH.CohortsPage)))
		mux.Handle("GET "+prefix+"/admin/reports/agent/{id}/detail", adminMW(http.HandlerFunc(reportH.AgentDetailPage)))
		mux.Handle("GET "+prefix+"/admin/reports/comparison", adminMW(http.HandlerFunc(reportH.ComparisonPage)))

		mux.Handle("GET "+prefix+"/admin/settings/public-tickets", adminMW(http.HandlerFunc(adminH.GetPublicTicketsSettings)))
		mux.Handle("PUT "+prefix+"/admin/settings/public-tickets", adminMW(http.HandlerFunc(adminH.UpdatePublicTicketsSettings)))
		mux.Handle("POST "+prefix+"/admin/settings/public-tickets", adminMW(http.HandlerFunc(adminH.UpdatePublicTicketsSettings)))
		// The Settings sub-pages (escalated.admin.settings.*).
		mux.Handle("GET "+prefix+"/admin/settings", adminMW(http.HandlerFunc(adminH.SettingsPage)))
		mux.Handle("POST "+prefix+"/admin/settings", adminMW(http.HandlerFunc(adminH.UpdateSettings)))
		mountMCPSettings(muxGroup{mux, prefix + "/admin", adminMW}, mcpPages)
		mux.Handle("GET "+prefix+"/admin/settings/csat", adminMW(http.HandlerFunc(adminH.CsatSettingsPage)))
		mux.Handle("POST "+prefix+"/admin/settings/csat", adminMW(http.HandlerFunc(adminH.UpdateCsatSettings)))
		mux.Handle("GET "+prefix+"/admin/settings/data-retention", adminMW(http.HandlerFunc(adminH.DataRetentionPage)))
		mux.Handle("POST "+prefix+"/admin/settings/data-retention", adminMW(http.HandlerFunc(adminH.UpdateDataRetention)))
		mux.Handle("GET "+prefix+"/admin/settings/database", adminMW(http.HandlerFunc(adminH.DatabaseConnectionPage)))
		mux.Handle("POST "+prefix+"/admin/settings/database", adminMW(http.HandlerFunc(adminH.UpdateDatabaseConnection)))
		mux.Handle("POST "+prefix+"/admin/settings/database/test", adminMW(http.HandlerFunc(adminH.TestDatabaseConnection)))
		mux.Handle("GET "+prefix+"/admin/settings/email", adminMW(http.HandlerFunc(adminH.EmailSettingsPage)))
		mux.Handle("POST "+prefix+"/admin/settings/email", adminMW(http.HandlerFunc(adminH.UpdateEmailSettings)))
		mux.Handle("GET "+prefix+"/admin/settings/widget", adminMW(http.HandlerFunc(adminH.GetWidgetSettings)))
		mux.Handle("PUT "+prefix+"/admin/settings/widget", adminMW(http.HandlerFunc(adminH.UpdateWidgetSettings)))
		// Admin > Settings > AI assist (docs/ai-assist.md).
		mountAIAssistSettings(muxGroup{mux: mux, prefix: prefix + "/admin", mw: adminMW}, aiH)

		// Users (host User table: list + grant/revoke admin/agent).
		// Audit log of admin changes (Laravel AuditLogController).
		mux.Handle("GET "+prefix+"/admin/audit-log", adminMW(http.HandlerFunc(auditH.Index)))
		mux.Handle("GET "+prefix+"/admin/users", adminMW(http.HandlerFunc(userH.Index)))
		mux.Handle("PATCH "+prefix+"/admin/users/{user}/role", adminMW(http.HandlerFunc(userH.UpdateRole)))
		// Admin > Settings > SSO, only while SSO is on.
		mountSSOSettings(muxGroup{mux: mux, prefix: prefix + "/admin", mw: func(h http.Handler) http.Handler { return adminMW(ssoGate(h)) }}, ssoH)

		// Roles (escalated.admin.roles.*) and the users page's role editor,
		// only while roles & permissions is on (404 otherwise).
		rolesGate := access.RequireFeature(esc.Features.RolesPermissions && roleH != nil)
		mountRoles(muxGroup{mux: mux, prefix: prefix + "/admin", mw: func(h http.Handler) http.Handler { return adminMW(rolesGate(h)) }}, roleH)

		if cfg.EnableNewsletters {
			mux.Handle("GET "+prefix+"/admin/newsletters", adminMW(http.HandlerFunc(newsletterH.CampaignIndex)))
			mux.Handle("GET "+prefix+"/admin/newsletters/new", adminMW(http.HandlerFunc(newsletterH.CampaignCreate)))
			mux.Handle("POST "+prefix+"/admin/newsletters", adminMW(http.HandlerFunc(newsletterH.CampaignStore)))
			mux.Handle("POST "+prefix+"/admin/newsletters/preview", adminMW(http.HandlerFunc(newsletterH.CampaignPreview)))
			mux.Handle("POST "+prefix+"/admin/newsletters/test", adminMW(http.HandlerFunc(newsletterH.CampaignTestSend)))
			mux.Handle("GET "+prefix+"/admin/newsletters/lists", adminMW(http.HandlerFunc(newsletterH.ListIndex)))
			mux.Handle("GET "+prefix+"/admin/newsletters/lists/new", adminMW(http.HandlerFunc(newsletterH.ListCreate)))
			mux.Handle("POST "+prefix+"/admin/newsletters/lists", adminMW(http.HandlerFunc(newsletterH.ListStore)))
			mux.Handle("GET "+prefix+"/admin/newsletters/lists/{list}", adminMW(http.HandlerFunc(newsletterH.ListShow)))
			mux.Handle("PUT "+prefix+"/admin/newsletters/lists/{list}", adminMW(http.HandlerFunc(newsletterH.ListUpdate)))
			mux.Handle("DELETE "+prefix+"/admin/newsletters/lists/{list}", adminMW(http.HandlerFunc(newsletterH.ListDestroy)))
			mux.Handle("POST "+prefix+"/admin/newsletters/lists/{list}/members", adminMW(http.HandlerFunc(newsletterH.ListAddMember)))
			mux.Handle("DELETE "+prefix+"/admin/newsletters/lists/{list}/members/{contactId}", adminMW(http.HandlerFunc(newsletterH.ListRemoveMember)))
			mux.Handle("POST "+prefix+"/admin/newsletters/lists/{list}/import", adminMW(http.HandlerFunc(newsletterH.ListImportCSV)))
			mux.Handle("GET "+prefix+"/admin/newsletters/templates", adminMW(http.HandlerFunc(newsletterH.TemplateIndex)))
			mux.Handle("GET "+prefix+"/admin/newsletters/templates/new", adminMW(http.HandlerFunc(newsletterH.TemplateCreate)))
			mux.Handle("POST "+prefix+"/admin/newsletters/templates", adminMW(http.HandlerFunc(newsletterH.TemplateStore)))
			mux.Handle("GET "+prefix+"/admin/newsletters/templates/{template}", adminMW(http.HandlerFunc(newsletterH.TemplateShow)))
			mux.Handle("PUT "+prefix+"/admin/newsletters/templates/{template}", adminMW(http.HandlerFunc(newsletterH.TemplateUpdate)))
			mux.Handle("DELETE "+prefix+"/admin/newsletters/templates/{template}", adminMW(http.HandlerFunc(newsletterH.TemplateDestroy)))
			mux.Handle("GET "+prefix+"/admin/newsletters/settings", adminMW(http.HandlerFunc(newsletterH.SettingsShow)))
			mux.Handle("PUT "+prefix+"/admin/newsletters/settings", adminMW(http.HandlerFunc(newsletterH.SettingsUpdate)))
			mux.Handle("GET "+prefix+"/admin/newsletters/{newsletter}", adminMW(http.HandlerFunc(newsletterH.CampaignShow)))
			// "{newsletter}/edit" would conflict with "lists/{list}" and
			// "templates/{template}" (both match ".../lists/edit"), which the
			// ServeMux refuses with a panic. "{newsletter}/{action}" is less
			// specific than both, so lists/edit and templates/edit go to their
			// show routes, as they do on chi, and only "edit" is answered here.
			mux.Handle("GET "+prefix+"/admin/newsletters/{newsletter}/{action}", adminMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.PathValue("action") != "edit" {
					http.NotFound(w, r)
					return
				}
				newsletterH.CampaignEdit(w, r)
			})))
			mux.Handle("PUT "+prefix+"/admin/newsletters/{newsletter}", adminMW(http.HandlerFunc(newsletterH.CampaignUpdate)))
			mux.Handle("DELETE "+prefix+"/admin/newsletters/{newsletter}", adminMW(http.HandlerFunc(newsletterH.CampaignDestroy)))
		}
	}
	return ticketSvc
}
