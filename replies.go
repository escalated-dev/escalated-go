package escalated

import (
	"context"
	"fmt"
	"strings"

	"github.com/escalated-dev/escalated-go/middleware"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
	"github.com/escalated-dev/escalated-go/services/email"
)

// Environment variables read for NotificationConfig.Replies fields left
// unset (through Config.Getenv).
const (
	EnvAgentEmailReplies                   = "ESCALATED_AGENT_EMAIL_REPLIES"
	EnvAgentEmailRepliesRequireAuth        = "ESCALATED_AGENT_EMAIL_REPLIES_REQUIRE_AUTH"
	EnvAgentEmailRepliesTrustedAuthservIDs = "ESCALATED_AGENT_EMAIL_REPLIES_TRUSTED_AUTHSERV_IDS"
	EnvReopenOnRequesterReply              = "ESCALATED_REOPEN_ON_REQUESTER_REPLY"
	EnvReopenOnAgentReply                  = "ESCALATED_REOPEN_ON_AGENT_REPLY"
	EnvStripQuotedRequesterReplies         = "ESCALATED_STRIP_QUOTED_REQUESTER_REPLIES"
)

// replyConfig is NotificationConfig.Replies with unset fields read from the
// environment.
func (c Config) replyConfig() email.ReplyConfig {
	r := c.Notifications.Replies
	if !r.AgentRepliesEnabled {
		if b, ok := email.ParseSettingBool(c.getenv(EnvAgentEmailReplies)); ok {
			r.AgentRepliesEnabled = b
		}
	}
	if r.AgentRepliesRequireAuthentication == nil {
		if b, ok := email.ParseSettingBool(c.getenv(EnvAgentEmailRepliesRequireAuth)); ok {
			r.AgentRepliesRequireAuthentication = &b
		}
	}
	if len(r.AgentRepliesTrustedAuthservIDs) == 0 {
		r.AgentRepliesTrustedAuthservIDs = email.ParseDomainList(c.getenv(EnvAgentEmailRepliesTrustedAuthservIDs))
	}
	if r.ReopenOnRequesterReply == "" {
		r.ReopenOnRequesterReply = strings.TrimSpace(c.getenv(EnvReopenOnRequesterReply))
	}
	if r.ReopenOnAgentReply == "" {
		r.ReopenOnAgentReply = strings.TrimSpace(c.getenv(EnvReopenOnAgentReply))
	}
	if !r.StripQuotedRequesterReplies {
		if b, ok := email.ParseSettingBool(c.getenv(EnvStripQuotedRequesterReplies)); ok {
			r.StripQuotedRequesterReplies = b
		}
	}
	return r
}

// wireReplies gives the notifier the reply-by-email options and the staff
// check.
func wireReplies(e *Escalated) *Escalated {
	if e.Notifier != nil {
		e.Notifier.Replies = e.ReplySettings()
		e.Notifier.IsStaff = func(ctx context.Context, id models.UserID) bool {
			staff, known := e.isStaff(ctx, id)
			return staff || !known
		}
	}
	return e
}

// ReplySettings returns the reply-by-email options: the settings table
// first (the admin Settings page), then NotificationConfig.Replies and its
// environment variables.
func (e *Escalated) ReplySettings() *email.ReplySettings {
	return &email.ReplySettings{Store: e.Store, Config: e.Config.replyConfig()}
}

// isStaff reports whether a user is an agent or an admin, from
// Config.TicketAccessUserResolver, else Config.APITokenOwner (which
// defaults to UserDirectory). known is false when neither is set.
func (e *Escalated) isStaff(ctx context.Context, id models.UserID) (staff, known bool) {
	if resolve := e.Config.TicketAccessUserResolver; resolve != nil {
		user, err := resolve(ctx, id)
		return err == nil && user != nil && (user.Agent || user.Admin), true
	}
	if owner := e.Config.APITokenOwner; owner != nil {
		o, err := owner(ctx, id)
		return err == nil && o != nil && (o.IsAgent || o.IsAdmin), true
	}
	return false, false
}

// agentDirectory is email.AgentDirectory over the Config callbacks.
type agentDirectory struct{ e *Escalated }

func (d agentDirectory) UserEmail(ctx context.Context, id models.UserID) (string, error) {
	if d.e.Config.UserEmail == nil {
		return "", nil
	}
	return d.e.Config.UserEmail(ctx, id)
}

// CanReply requires the user to be staff (fail closed when nothing can say
// so), to see the ticket (visibility, departments, accounts), and, while
// roles & permissions is on, reply.create (reply.create_internal for a
// note).
func (d agentDirectory) CanReply(ctx context.Context, id models.UserID, ticket *models.Ticket, internal bool) (bool, error) {
	if staff, _ := d.e.isStaff(ctx, id); !staff {
		return false, nil
	}
	if d.e.Access != nil && !d.e.Access.CanViewUser(ctx, id, ticket.ID, true) {
		return false, nil
	}
	if d.e.Features.RolesPermissions {
		roles := d.e.Roles()
		if roles == nil {
			return false, nil
		}
		granted, err := roles.PermissionsOf(ctx, id)
		if err != nil {
			return false, err
		}
		want := "reply.create"
		if internal {
			want = "reply.create_internal"
		}
		for _, slug := range granted {
			if slug == want {
				return true, nil
			}
		}
		return false, nil
	}
	return true, nil
}

// rejectionLimiter is Config.GuestRateLimit.Store when set (shared between
// instances), else one in-memory store per Escalated.
func (e *Escalated) rejectionLimiter() email.RateLimitStore {
	if store := e.Config.GuestRateLimit.Store; store != nil {
		return store
	}
	e.rejectionLimiterOnce.Do(func() { e.rejectionLimiterStore = middleware.NewMemoryGuestRateLimitStore() })
	return e.rejectionLimiterStore
}

// InboundEmailService builds the inbound email pipeline for the host's
// webhook handler (handlers.NewInboundEmailHandler) from the config: the
// router with NotificationConfig's domain and inbound secret, the
// reply-by-email options, agent replies by email (Config.UserEmail looks
// agents up; Config.TicketAccessUserResolver or APITokenOwner says who is
// staff; rejection notices go out through Config.Mailer), and requester
// replies matched with Config.UserEmail. tickets writes the replies and
// new tickets (services.TicketService behind the host's adapter).
func (e *Escalated) InboundEmailService(tickets email.TicketWriter) *email.InboundEmailService {
	n := e.Config.Notifications
	domain := notificationDomain(n)
	if domain == "" {
		domain = "escalated.dev"
	}
	svc := email.NewInboundEmailService(email.NewInboundRouter(e.Store, domain, n.InboundSecret), tickets).
		WithReceipts(e.Config.DB, e.Config.TablePrefix).
		WithReplySettings(e.ReplySettings())
	agents := email.AgentReplies{Directory: agentDirectory{e: e}, Limiter: e.rejectionLimiter()}
	if e.Config.Mailer != nil {
		base := strings.TrimRight(n.BaseURL, "/")
		mailer := &services.AgentReplyRejectionMailer{Mailer: e.Config.Mailer, From: e.Config.MailFrom}
		if base != "" {
			prefix := base + e.Config.RoutePrefix
			mailer.TicketURL = func(t *models.Ticket) string { return fmt.Sprintf("%s/agent/tickets/%d", prefix, t.ID) }
		}
		agents.Notifier = mailer
	}
	svc.WithAgentReplies(agents)
	if e.Config.UserEmail != nil {
		svc.WithRequesterEmailResolver(requesterEmails{e: e})
	}
	return svc
}

// requesterEmails is email.RequesterEmailResolver over Config.UserEmail.
type requesterEmails struct{ e *Escalated }

func (r requesterEmails) RequesterEmail(ctx context.Context, t *models.Ticket) (string, error) {
	if t.RequesterID == nil || t.RequesterID.Empty() {
		return "", nil
	}
	return r.e.Config.UserEmail(ctx, *t.RequesterID)
}
