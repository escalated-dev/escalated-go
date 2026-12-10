package escalated

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/escalated-dev/escalated-go/handlers"
	"github.com/escalated-dev/escalated-go/middleware"
	"github.com/escalated-dev/escalated-go/services/ai"
)

// EnvAIEnabled is the fallback for the ai_enabled setting when
// AIConfig.Defaults does not set it: ESCALATED_AI_ENABLED=true.
const EnvAIEnabled = "ESCALATED_AI_ENABLED"

// EnvAITimeout is the provider timeout in seconds when AIConfig.Timeout is
// zero: ESCALATED_AI_TIMEOUT=90.
const EnvAITimeout = "ESCALATED_AI_TIMEOUT"

// AIConfig configures AI assist (docs/ai-assist.md). Every ai_* setting is
// an admin setting stored in the settings store; Defaults are the fallbacks
// until an admin saves one.
type AIConfig struct {
	// Defaults are the fallbacks for the ai_* admin settings, keyed like
	// them ("ai_enabled": "1", "ai_max_output_tokens": "1200"). A value an
	// admin saved wins. ai_enabled falls back to ESCALATED_AI_ENABLED
	// (through Config.Getenv), then off.
	Defaults map[string]string

	// Timeout is how long a provider gets to answer. Zero reads
	// ESCALATED_AI_TIMEOUT (seconds), else 60 seconds.
	Timeout time.Duration

	// MaxContextCharacters caps the ticket text sent with a prompt; the
	// oldest messages are left out first. Zero means 24000.
	MaxContextCharacters int

	// AppName names the help desk in the system prompt ("You help a human
	// customer support agent at Acme") and to OpenRouter. Empty leaves the
	// name out of the prompt and sends "Escalated" to OpenRouter.
	AppName string

	// HTTPClient sends the provider requests. Nil builds one with Timeout, a
	// 10 second connect timeout, and no redirects.
	HTTPClient *http.Client

	// RateLimitStore counts each agent's requests against
	// ai_requests_per_minute. Nil counts in memory, per process; give
	// several instances a shared store.
	RateLimitStore middleware.GuestRateLimitStore
}

// AIAssist returns AI assist: its settings, connections, usage log and the
// three features. Nil without a database.
func (e *Escalated) AIAssist() *ai.Assist {
	if e.Config.DB == nil {
		return nil
	}
	e.aiOnce.Do(func() {
		cfg := e.Config
		defaults := map[string]string{}
		for k, v := range cfg.AI.Defaults {
			defaults[k] = v
		}
		if _, ok := defaults["ai_enabled"]; !ok {
			if v := strings.TrimSpace(cfg.getenv(EnvAIEnabled)); v != "" {
				defaults["ai_enabled"] = v
			}
		}
		timeout := cfg.AI.Timeout
		if timeout <= 0 {
			if n, err := strconv.Atoi(strings.TrimSpace(cfg.getenv(EnvAITimeout))); err == nil && n > 0 {
				timeout = time.Duration(n) * time.Second
			}
		}
		limiter := ai.RateLimitStore(cfg.AI.RateLimitStore)
		if cfg.AI.RateLimitStore == nil {
			limiter = middleware.NewMemoryGuestRateLimitStore()
		}
		settings := &ai.Settings{Store: e.Store, Defaults: defaults}
		key := e.accessKey()
		e.aiAssist = &ai.Assist{
			Settings:    settings,
			Connections: &ai.Connections{DB: cfg.DB, Prefix: cfg.TablePrefix, Secret: key},
			Requests:    &ai.Requests{DB: cfg.DB, Prefix: cfg.TablePrefix, Secret: key},
			Client: &ai.Client{
				HTTP:    cfg.AI.HTTPClient,
				Timeout: timeout,
				AppName: cfg.AI.AppName,
				AppURL:  strings.TrimRight(cfg.Notifications.BaseURL, "/"),
			},
			Context: &ai.TicketContext{
				Store:         e.Store,
				DB:            cfg.DB,
				Prefix:        cfg.TablePrefix,
				Settings:      settings,
				Names:         cfg.UserName,
				Emails:        cfg.UserEmail,
				MaxCharacters: cfg.AI.MaxContextCharacters,
				KnowledgeBaseEnabled: func(ctx context.Context) bool {
					return handlers.KBSettingsFromStore(ctx, e.Store).KnowledgeBaseEnabled
				},
			},
			Limiter: limiter,
			AppName: cfg.AI.AppName,
		}
	})
	return e.aiAssist
}
