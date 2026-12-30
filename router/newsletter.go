package router

import (
	"context"
	"net/http"

	escalated "github.com/escalated-dev/escalated-go"
	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/services/newsletter"
)

type newsletterMailerAdapter struct {
	mailer escalated.NewsletterMailer
}

func (a newsletterMailerAdapter) SendNewsletter(ctx context.Context, msg newsletter.MailMessage) error {
	return a.mailer.SendNewsletter(ctx, escalated.NewsletterMail{
		To:       msg.To,
		From:     msg.From,
		ReplyTo:  msg.ReplyTo,
		Subject:  msg.Subject,
		HTML:     msg.HTML,
		Headers:  msg.Headers,
		TestSend: msg.TestSend,
	})
}

func newNewsletterStack(esc *escalated.Escalated) (*handlers.NewsletterHandler, *newsletter.Worker) {
	cfg := esc.Config
	store := newsletter.NewSQLStore(cfg.DB, cfg.TablePrefix, cfg.DatabaseDialect)
	bounces := newsletter.NewBounceSuppressionStore(store)
	segments := newsletter.NewContactSegmentResolver(store)
	planner := newsletter.NewNewsletterPlanner(store, segments, bounces)
	renderer := newsletter.NewRenderer(newsletter.Config{
		LinkKey:             store.LinkKey,
		BaseURL:             cfg.Newsletters.BaseURL,
		DefaultTheme:        cfg.Newsletters.DefaultTheme,
		TrackingEnabled:     cfg.Newsletters.TrackingEnabled,
		ThemesDir:           cfg.Newsletters.ThemesDir,
		BatchSize:           cfg.Newsletters.BatchSize,
		ClaimTimeoutMinutes: cfg.Newsletters.ClaimTimeoutMinutes,
		AutoPauseBounceRate: cfg.Newsletters.AutoPauseBounceRate,
		AutoPauseThreshold:  cfg.Newsletters.AutoPauseThreshold,
		EnableNewsletters:   cfg.EnableNewsletters,
		Brand: newsletter.Brand{
			Name:            cfg.Newsletters.BrandName,
			Accent:          cfg.Newsletters.BrandAccent,
			LogoURL:         cfg.Newsletters.BrandLogoURL,
			PhysicalAddress: cfg.Newsletters.BrandPhysicalAddress,
		},
	})
	var mailer newsletter.Mailer
	if cfg.NewsletterMailer != nil {
		mailer = newsletterMailerAdapter{mailer: cfg.NewsletterMailer}
	}
	dispatcher := newsletter.NewNewsletterDispatcher(store, renderer, mailer, newsletter.DispatcherConfig{
		EnableNewsletters:   cfg.EnableNewsletters,
		BatchSize:           cfg.Newsletters.BatchSize,
		RateLimitPerMinute:  cfg.Newsletters.RateLimitPerMinute,
		ClaimTimeoutMinutes: cfg.Newsletters.ClaimTimeoutMinutes,
		AutoPauseBounceRate: cfg.Newsletters.AutoPauseBounceRate,
		AutoPauseThreshold:  cfg.Newsletters.AutoPauseThreshold,
		BaseURL:             cfg.Newsletters.BaseURL,
	})
	tracker := newsletter.NewNewsletterTracker(store, bounces)
	h := handlers.NewNewsletterHandler(store, esc.Renderer, renderer, planner, tracker, mailer, cfg.UserIDFunc, newsletterPermission(esc), handlers.NewsletterHandlerConfig{
		Enabled:            cfg.EnableNewsletters,
		DefaultFrom:        cfg.Newsletters.DefaultFrom,
		DefaultReplyTo:     cfg.Newsletters.DefaultReplyTo,
		DefaultTheme:       cfg.Newsletters.DefaultTheme,
		TrackingEnabled:    cfg.Newsletters.TrackingEnabled,
		ThemesDir:          cfg.Newsletters.ThemesDir,
		RateLimitPerMinute: cfg.Newsletters.RateLimitPerMinute,
		BatchSize:          cfg.Newsletters.BatchSize,
	})
	worker := newsletter.NewWorker(store, planner, dispatcher, func() bool { return cfg.EnableNewsletters })
	return h, worker
}

// newsletterPermission is the newsletter screens' permission check: the
// host's NewsletterPermissionCheck, if any, and with roles & permissions on
// the user's roles as well (newsletters.manage, newsletters.send). With it
// off and no host check, the admin gate alone decides.
func newsletterPermission(esc *escalated.Escalated) func(*http.Request, string) bool {
	host := esc.Config.NewsletterPermissionCheck
	if !esc.Features.RolesPermissions {
		if host == nil {
			return nil
		}
		return host
	}
	sharer := esc.AccessSharer()
	return func(r *http.Request, permission string) bool {
		if host != nil && !host(r, permission) {
			return false
		}
		return sharer.Allows(r, permission)
	}
}
