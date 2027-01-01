package escalated

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/escalated-dev/escalated-go/ticketaccess"

	"github.com/escalated-dev/escalated-go/access"
	"github.com/escalated-dev/escalated-go/actions"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/middleware"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/plugins"
	"github.com/escalated-dev/escalated-go/services"
	"github.com/escalated-dev/escalated-go/services/email"
)

// NewsletterPermissionCheck lets hosts with granular permissions enforce
// newsletter slugs. Return true for admins that should have all newsletter
// access. When nil, the package relies on AdminCheck, matching the rest of
// this backend.
type NewsletterPermissionCheck func(r *http.Request, permission string) bool

// NewsletterMail is the rendered outbound newsletter message handed to the
// host application's mail adapter.
type NewsletterMail struct {
	To       string
	From     string
	ReplyTo  string
	Subject  string
	HTML     string
	Headers  map[string]string
	TestSend bool
}

// NewsletterMailer sends rendered newsletter messages. It is optional; sending
// endpoints and the dispatcher fail deliveries when no mailer is configured.
type NewsletterMailer interface {
	SendNewsletter(ctx context.Context, msg NewsletterMail) error
}

// NewsletterConfig controls the optional newsletter subsystem.
type NewsletterConfig struct {
	BaseURL              string
	DefaultFrom          string
	DefaultReplyTo       string
	DefaultTheme         string
	TrackingEnabled      bool
	ThemesDir            string
	BatchSize            int
	RateLimitPerMinute   int
	ClaimTimeoutMinutes  int
	AutoPauseBounceRate  float64
	AutoPauseThreshold   int
	BrandName            string
	BrandAccent          string
	BrandLogoURL         string
	BrandPhysicalAddress string
}

// NotificationConfig configures the ticket notification emails.
type NotificationConfig struct {
	// Disabled turns the notification emails off while keeping Mailer for
	// guest verification codes.
	Disabled bool

	// Domain is used in Message-IDs (<ticket-{id}@Domain>) and the signed
	// Reply-To. Defaults to the host of BaseURL, else "escalated.dev".
	Domain string

	// InboundSecret, when set, gives every email a signed Reply-To
	// (reply+{id}.{hmac}@Domain) that the inbound email routes verify.
	InboundSecret string

	// BaseURL is the public origin of the app (https://support.example.com).
	// When set, emails link agents to {BaseURL}{RoutePrefix}/agent/tickets/{id}
	// and signed-in requesters to {BaseURL}{RoutePrefix}/tickets/{id}.
	BaseURL string

	// Branding styles the HTML emails. Zero values use
	// services.DefaultEmailBranding.
	Branding services.EmailBranding

	// OmitMessageIDHeader leaves the Message-ID header out of the messages
	// handed to Mailer, for a host mailer that sets its own Message-ID and
	// refuses one in the headers. Default false: Escalated sets
	// Message-ID on the new-ticket email (<ticket-{id}@Domain>) and on reply
	// emails, and In-Reply-To / References to the new-ticket id on the rest.
	// With it on, In-Reply-To and References are still set, and each
	// message's id is in services.Mail.MessageID for a mailer that can pass
	// it on another way. See docs/notification-emails.md#threading.
	OmitMessageIDHeader bool

	// Replies is the configured fallback for the reply-by-email options:
	// agent replies by email, sender checks, reopening on an emailed reply
	// and cutting quoted history. An admin can change each on the Settings
	// page, and a saved value wins. Unset fields also read
	// ESCALATED_AGENT_EMAIL_REPLIES,
	// ESCALATED_AGENT_EMAIL_REPLIES_REQUIRE_AUTH,
	// ESCALATED_AGENT_EMAIL_REPLIES_TRUSTED_AUTHSERV_IDS (comma-separated),
	// ESCALATED_REOPEN_ON_REQUESTER_REPLY, ESCALATED_REOPEN_ON_AGENT_REPLY and
	// ESCALATED_STRIP_QUOTED_REQUESTER_REPLIES (through Getenv). The zero
	// value, with none of those set, is the behaviour from before them.
	// Agent replies also need InboundSecret. See
	// docs/agent-email-replies.md.
	Replies email.ReplyConfig

	// Sync sends inline instead of in the background (tests).
	Sync bool
}

// Config holds the configuration for the Escalated support ticket system.
type Config struct {
	Visibility               string
	Accounts                 ticketaccess.AccountConfig
	TargetedSLAs             bool
	TicketAccessUserResolver func(context.Context, models.UserID) (*ticketaccess.User, error)

	// RoutePrefix is the URL prefix for all Escalated routes (e.g., "/support").
	// Defaults to "/escalated".
	RoutePrefix string

	// RouteOverrides replaces or adds names in the route list the pages read
	// from the ziggy prop (Escalated.RouteList): a URI ("support/login",
	// "/sign-in"; {param} placeholders) and its methods (GET when empty). An
	// override with an empty URI removes the name. Use it for "login", which
	// is the host's, or to point a name at a route of your own.
	RouteOverrides map[string]NamedRoute

	// UIEnabled controls whether Inertia-powered UI routes are mounted.
	// When false, only JSON API handlers are registered.
	UIEnabled bool

	// Debug turns on debug mode (default false). While it is on, an Inertia
	// visit to an Escalated page that fails with a 500 is not answered with
	// the generic Escalated/Error page: the handler's own 500 response goes
	// out as written and a panic is re-raised for the host's recoverer, the
	// way escalated-laravel leaves a 500 to the framework's debug page under
	// APP_DEBUG. Other statuses still get the page. Never turn it on in
	// production: the handler's 500 text can name tables and queries.
	Debug bool

	// EnableNewsletters controls route registration and dispatch. Defaults off.
	EnableNewsletters bool

	// EnableWidget mounts the embeddable support widget's public routes under
	// {RoutePrefix}/widget: embed.js, plus config, articles, tickets and chat
	// behind handlers.WidgetCORS. Defaults off, so hosts that wire the widget
	// handlers themselves keep doing so. Widget.Enabled still switches the
	// endpoints on and off once they are mounted. See
	// docs/embedding-the-widget.md.
	EnableWidget bool

	// Widget configures the mounted widget routes (EnableWidget).
	Widget handlers.WidgetConfig

	// GuestRoutes mounts the guest routes: the guest ticket pages
	// ({RoutePrefix}/guest/...), the guest API ({RoutePrefix}/api/guest/...)
	// and the mobile guest API ({RoutePrefix}/api/mobile/guest/...), all
	// unauthenticated. Nil reads ESCALATED_GUEST_ROUTES and, when that is
	// unset, mounts them, as before. Set it to false on an install nobody
	// reaches as a guest (a staff-only install): the routes are then not
	// registered at all and their names leave the ziggy route list. See
	// GuestRoutesEnabled and docs/configuration.md.
	GuestRoutes *bool

	// CustomerMiddleware is extra middleware for the customer routes
	// ({RoutePrefix}/tickets/...) and the knowledge base reader pages
	// ({RoutePrefix}/kb/...), applied in order after the package's own
	// (signed-in user, customer presence; the knowledge base settings). Empty
	// by default, which leaves those routes open to any signed-in user (the
	// knowledge base to anyone while it is public). A host makes the portal
	// staff-only with middleware that refuses everyone else, e.g.
	// middleware.RequireAgentOrAdmin(cfg.AgentCheck, cfg.AdminCheck), together
	// with GuestRoutes false and EnableWidget off. See docs/configuration.md.
	CustomerMiddleware []func(http.Handler) http.Handler

	// Scheduling controls the package's own runner for the recurring jobs (SLA
	// checks, snooze wake-ups, escalation rules, automations). See
	// Escalated.StartScheduler.
	Scheduling SchedulingConfig

	// Newsletters contains runtime defaults for the optional newsletter system.
	Newsletters NewsletterConfig

	// NewsletterMailer sends newsletter email. Required for dispatch/test-send.
	NewsletterMailer NewsletterMailer

	// NewsletterPermissionCheck optionally enforces newsletters.manage and
	// newsletters.send beyond AdminCheck: the host's own gate. With roles &
	// permissions on (Access), the user's roles must grant the permission
	// as well.
	NewsletterPermissionCheck NewsletterPermissionCheck

	// Access holds the install-level access switches (ADR
	// 2026-10-29-configurable-access-features), all off by default. A nil
	// switch reads its environment variable, ESCALATED_ROLES_PERMISSIONS.
	// They are never read from the settings table. See
	// docs/access-control.md.
	Access access.Config

	// TablePrefix is the prefix for all database tables (e.g., "escalated_").
	// Defaults to "escalated_".
	TablePrefix string

	// DatabaseDialect names the SQL dialect Escalated writes. Leave it empty and
	// New detects it from the database DB is connected to; set it to skip
	// detection. Supported values: "postgres", "sqlite".
	DatabaseDialect string

	// AdminCheck returns true if the current request is from an admin user.
	// This is called by middleware to gate access to admin routes.
	AdminCheck func(r *http.Request) bool

	// AgentCheck returns true if the current request is from an agent user.
	// This is called by middleware to gate access to agent routes.
	AgentCheck func(r *http.Request) bool

	// UserIDFunc extracts the current user's ID from a request.
	// Used for assigning tickets, tracking activity causers, etc.
	UserIDFunc func(r *http.Request) models.UserID

	// DB is the database connection used by the default store implementations.
	DB *sql.DB

	// UserDirectory is the host's bridge to its own users table.
	// Required only for the admin users-management page
	// (GET/PATCH /admin/users); when nil that page renders an empty
	// list and the PATCH endpoint responds 501. See
	// handlers.UserDirectory for the contract.
	UserDirectory handlers.UserDirectory

	// SkillAgentDirectory lists agents for the Skills admin form. Optional;
	// when nil, available_agents is empty. See handlers.SkillAgentDirectory.
	SkillAgentDirectory handlers.SkillAgentDirectory

	// TicketActions registers host-defined custom action buttons for the agent
	// ticket screen. Each visible action is exposed on the ticket responses and,
	// when triggered, records an internal note and invokes OnCustomAction.
	TicketActions []actions.TicketAction

	// OnCustomAction, when set, is invoked after a custom ticket action is
	// triggered (and the audit note recorded). This is where the host runs its
	// own work (CRM sync, etc.).
	OnCustomAction func(ctx context.Context, e actions.CustomActionEvent) error

	// TicketSubjectResolver loads a host model for presentation when serializing
	// ticket subjects. When nil or when lookup fails, subjects render with
	// title=type#id and missing=true.
	TicketSubjectResolver func(subjectType, subjectID string) (models.TicketSubject, bool)

	// TicketSubjectTypes is the allowlist of subject_type values permitted via the
	// agent/API attach endpoints. Leave empty to disable API attaching; programmatic
	// AttachSubject still works when the allowlist is empty.
	TicketSubjectTypes []string

	// APIAuth holds host-app authentication callbacks for the general JSON API
	// (/api/auth/*). Escalated owns no credentials or sessions; configure only
	// the callbacks the app needs. Unconfigured endpoints respond 501. See
	// handlers.APIAuth.
	APIAuth handlers.APIAuth

	// APITokensEnabled lets the REST API (/api/tickets, /api/departments,
	// /api/tags) authenticate with an API token an admin issued on the API
	// Tokens page, sent as `Authorization: Bearer <token>`. A token acts as
	// its owner, narrowed by its abilities: it needs the agent ability (or *)
	// to reach the API, and its owner must still be staff (APITokenOwner).
	//
	// Off by default: the page still issues tokens, but they authenticate
	// nothing and the API is left to AgentCheck and AdminCheck as before. A
	// bearer header the package did not issue is always left to those checks,
	// so a host that authenticates the API with tokens of its own keeps
	// working with this on. See docs/api-tokens.md.
	APITokensEnabled bool

	// APITokenOwner reports whether a token's owner still exists and is an
	// agent or admin, checked on every token request. Defaults to
	// UserDirectory.GetUser (integer user ids). With neither, tokens cannot be
	// issued or used.
	APITokenOwner handlers.APITokenOwnerFunc

	// StaffPermissions supplies permission slugs for staff REST and MCP
	// when built-in roles are off. A nil callback keeps the host staff
	// gate as the only authority. An empty result grants no actions.
	StaffPermissions func(context.Context, models.UserID) ([]string, error)

	// MCP configures the MCP server agents connect their AI assistants to
	// ({RoutePrefix}/api/mcp). It is off until an admin turns it on under
	// Admin > Settings > MCP, and does not need APITokensEnabled. See
	// docs/mcp.md.
	MCP MCPConfig

	// GuestRateLimit caps the unauthenticated guest endpoints per client IP:
	// ticket submissions (POST /api/guest/tickets) at 5 a minute and guest
	// replies at 10 a minute by default, answering 429 with Retry-After. The
	// widget routes use the same limits plus a general request budget
	// (RequestsPerMinute, default 60; WidgetConfig.RateLimitPerMin overrides
	// it for the widget). The
	// zero value is enabled with those defaults and an in-memory store; set
	// Store for a counter shared between instances. Behind a proxy, every guest
	// shares the proxy's address unless a trusted real-IP middleware runs first
	// or ClientIP is set. See middleware.GuestRateLimitConfig.
	GuestRateLimit middleware.GuestRateLimitConfig

	// Mailer delivers Escalated's outbound email: guest verification codes
	// and ticket notifications. Escalated renders each message and hands it
	// over; the host owns the transport. Nil logs the recipient and subject
	// of each message and sends nothing (services.LogMailSender), so guest
	// verification cannot complete until a Mailer is set.
	Mailer services.MailSender

	// MailFrom is the From address on Escalated's email. Empty leaves it to
	// the Mailer.
	MailFrom string

	// ChatAgentOnline is a host's own check that an agent is taking chats. Chat
	// routing and the widget's chat availability first require the agent's
	// own status to be "online" (Escalated.ChatAgentOnline); when set, this
	// must also say yes. Nil leaves the agent's status alone to decide.
	ChatAgentOnline func(ctx context.Context, agentID models.UserID) (bool, error)

	// ChatAgentName returns an agent's display name for the widget's chat
	// transcript. Nil (or "") shows "Support".
	ChatAgentName func(ctx context.Context, agentID models.UserID) string

	// UserEmail returns a host user's email address. Notification emails to
	// agents, followers and signed-in requesters use it; nil means those are
	// not emailed (guest requesters still are). Escalated owns no users table.
	UserEmail func(ctx context.Context, id models.UserID) (string, error)

	// UserName returns a host user's display name for the shared pages:
	// requesters, assignees, reply authors and activity causers. Nil (or "")
	// shows staff as "Support" and a signed-in requester as "Unknown".
	// Guests are named from their ticket. Escalated owns no users table.
	UserName func(ctx context.Context, id models.UserID) string

	// Notifications configures the ticket notification emails, sent through
	// Mailer. Nothing is sent while Mailer is nil. See
	// docs/notification-emails.md.
	Notifications NotificationConfig

	// GuestAccess configures verified guest access: email codes, expiring
	// grants and the legacy-token transition. Set Secret in production. See
	// docs/guest-access.md.
	GuestAccess services.GuestAccessConfig

	// ImportAdapters are the sources the admin Import wizard imports from
	// (escalated-laravel's import.adapters filter). Escalated ships none: a
	// Zendesk or Freshdesk adapter is the host's, or a plugin package's.
	ImportAdapters []services.ImportAdapter

	// ImportSecret seals import credentials while they wait between the
	// wizard's steps and on the import job. Empty uses GuestAccess.Secret.
	ImportSecret string

	// UserIDByEmail finds a host user by email for imports: agents must
	// exist; contacts that do import as that user, others as guests.
	UserIDByEmail func(ctx context.Context, email string) (models.UserID, error)

	// ImportDispatcher hands a started import job's id to the host's queue,
	// whose worker calls Escalated.Imports().Run. Nil runs it in a goroutine.
	ImportDispatcher func(jobID string)

	// ImportAttachmentStorage stores the bytes of imported attachments (an
	// email.LocalFileStorage rooted outside anything the web server serves,
	// or the host's S3/GCS AttachmentStorage). Files are served only through
	// the authorised attachment download route. Nil fails every imported
	// attachment, so nothing is written to an unknown place.
	ImportAttachmentStorage services.ImportAttachmentStorage

	// AttachmentFiles deletes the files of attachments that data retention
	// purges; email.LocalFileStorage does, and so does any storage with a
	// Delete method (services.AttachmentDeleter). Set it to the storage that
	// holds your attachments. Nil uses ImportAttachmentStorage when it can
	// delete; otherwise the rows are purged and the files are left to you.
	AttachmentFiles services.AttachmentDeleter

	// ImportAttachmentMaxBytes caps one imported attachment. Zero uses
	// Laravel's live-upload limit, 10240 KB.
	ImportAttachmentMaxBytes int64

	// Plugins registers native plugins (Go code implementing plugins.Plugin)
	// and switches on the SDK plugin runtime. Every plugin is listed on Admin >
	// Plugins, inactive until an admin activates it. See docs/plugins.md.
	Plugins plugins.Config

	// UI holds the UI options. UI.Embed moves the admin into the host's own
	// admin panel (ADR 2026-11-05-embeddable-admin); off by default. See
	// docs/embedding-admin.md and Config.EmbedAdmin.
	UI UIConfig

	// AgentPanel configures the agent panel's data: the agents' in-app
	// notifications, customer presence and the notification broadcaster. See
	// docs/agent-panel.md.
	AgentPanel AgentPanelConfig

	// AI configures AI assist for agents: Suggest reply, Summarize and
	// Rewrite, sent to a provider connection an admin adds under Admin >
	// Settings > AI assist. Off until an admin turns it on. See
	// docs/ai-assist.md.
	AI AIConfig

	// UserKeyType is the kind of key the host's users have, which sets the
	// column type of every host user id when Migrate creates the tables:
	// "uuid", "string" or "varchar" make them VARCHAR(255); "int", "bigint"
	// or empty leave them BIGINT. Empty reads ESCALATED_USER_KEY_TYPE
	// (through Getenv). See Migrate and docs/configuration.md.
	UserKeyType string

	// Getenv reads the environment variables that settings left unset fall
	// back to: ESCALATED_GUEST_ROUTES (GuestRoutes), ESCALATED_USER_KEY_TYPE
	// (UserKeyType), ESCALATED_EMBED* (UI.Embed),
	// ESCALATED_WIDGET_ALLOWED_ORIGINS (Widget.AllowedOrigins, when empty)
	// and, unless Access.Getenv is set, the access switches
	// (ESCALATED_ROLES_PERMISSIONS, ESCALATED_TWO_FACTOR*, ESCALATED_SSO*).
	// Nil is os.Getenv, so the process environment decides, as before. A
	// host framework that loads .env into its own configuration rather than
	// the process environment passes its own lookup here; a field set in
	// Config always wins over the environment.
	Getenv func(key string) string
}

// getenv is Getenv, else os.Getenv.
func (c Config) getenv(key string) string {
	if c.Getenv != nil {
		return c.Getenv(key)
	}
	return os.Getenv(key)
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() Config {
	return Config{
		Visibility:  "all",
		RoutePrefix: "/escalated",
		UIEnabled:   true,
		TablePrefix: "escalated_",
		Widget:      handlers.DefaultWidgetConfig(),
		// Left empty on purpose: New detects it from Config.DB. A default of
		// "postgres" here is what let a SQLite host reach the PostgreSQL store
		// with no error at startup.
		Newsletters: NewsletterConfig{
			DefaultTheme:        "default",
			TrackingEnabled:     true,
			BatchSize:           50,
			RateLimitPerMinute:  60,
			ClaimTimeoutMinutes: 10,
			AutoPauseBounceRate: 0.05,
			AutoPauseThreshold:  100,
			BrandAccent:         "#2563eb",
		},
		// Placeholders that refuse everyone: SetupCheck reports each one
		// the host leaves in place.
		AdminCheck: noStaffCheck,
		AgentCheck: noStaffCheck,
		UserIDFunc: noUserID,
	}
}

// EnvGuestRoutes switches the guest routes off when GuestRoutes is nil:
// ESCALATED_GUEST_ROUTES=false (or 0, off, no). Unset leaves them on.
const EnvGuestRoutes = "ESCALATED_GUEST_ROUTES"

// GuestRoutesEnabled reports whether the guest routes are mounted:
// GuestRoutes, else ESCALATED_GUEST_ROUTES (through Getenv), else true.
func (c Config) GuestRoutesEnabled() bool {
	if c.GuestRoutes != nil {
		return *c.GuestRoutes
	}
	raw := strings.ToLower(strings.TrimSpace(c.getenv(EnvGuestRoutes)))
	switch raw {
	case "off", "no":
		return false
	}
	// Unset or unreadable keeps the routes, as before the switch existed.
	on, err := strconv.ParseBool(raw)
	return err != nil || on
}

// CustomerRoutes wraps h in Config.CustomerMiddleware, the first entry
// outermost. The routers use it for the customer and knowledge base pages.
func (c Config) CustomerRoutes(h http.Handler) http.Handler {
	for i := len(c.CustomerMiddleware) - 1; i >= 0; i-- {
		if mw := c.CustomerMiddleware[i]; mw != nil {
			h = mw(h)
		}
	}
	return h
}

// TableName returns the full table name with prefix applied.
func (c Config) TableName(name string) string {
	return c.TablePrefix + name
}
