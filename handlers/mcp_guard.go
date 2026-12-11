package handlers

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MCPRateLimitStore counts requests in fixed windows;
// middleware.GuestRateLimitStore satisfies it.
type MCPRateLimitStore interface {
	Hit(ctx context.Context, key string, window time.Duration) (count int, resetIn time.Duration, err error)
}

// MCPGuard runs in front of the MCP endpoint (docs/mcp.md), in this order:
//
//   - 404 while the admin has not turned MCP on, so an install that never
//     enables it has no endpoint that answers;
//   - 403 for a browser Origin that is neither this server's, BaseURL's nor
//     listed in AllowedOrigins (the transport's DNS rebinding rule). Desktop
//     and command-line clients send no Origin;
//   - 401 without a bearer token, and the token check (Auth, with
//     MCPEndpoint set). Every 401 carries `WWW-Authenticate: Bearer
//     realm="escalated"`;
//   - the per-token rate limit: RequestsPerMinute (60 when zero) per token.
//
// What passes reaches next with the token's identity in the context, so the
// ticket visibility and permissions that follow are the token owner's.
type MCPGuard struct {
	Settings          *MCPSettings
	Auth              *APITokenAuth
	BaseURL           string
	AllowedOrigins    []string
	RequestsPerMinute int
	Limiter           MCPRateLimitStore
}

// Middleware wraps next.
func (g *MCPGuard) Middleware(next http.Handler) http.Handler {
	limited := g.rateLimit(next)
	authed := g.Auth.Middleware(limited)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.Settings.Enabled(r.Context()) {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !g.originAllowed(origin, r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "This origin may not use the MCP endpoint."})
			return
		}
		w = &challengeWriter{ResponseWriter: w}
		if bearerToken(r) == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Unauthenticated."})
			return
		}
		authed.ServeHTTP(w, r)
	})
}

func (g *MCPGuard) originAllowed(origin string, r *http.Request) bool {
	want := strings.TrimRight(strings.ToLower(origin), "/")
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	candidates := append([]string{scheme + "://" + r.Host, g.BaseURL}, g.AllowedOrigins...)
	for _, candidate := range candidates {
		u, err := url.Parse(strings.TrimSpace(candidate))
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		if strings.ToLower(u.Scheme+"://"+u.Host) == want {
			return true
		}
	}
	return false
}

// rateLimit counts each request against its token: 429 with Retry-After
// over the limit, as escalated-laravel's staff API limit answers.
func (g *MCPGuard) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := APITokenFrom(r.Context())
		if g.Limiter == nil || id == nil {
			next.ServeHTTP(w, r)
			return
		}
		limit := g.RequestsPerMinute
		if limit <= 0 {
			limit = 60
		}
		count, resetIn, err := g.Limiter.Hit(r.Context(), "escalated-mcp:"+strconv.FormatInt(id.Token.ID, 10), time.Minute)
		if err != nil {
			log.Printf("escalated: MCP rate limit: %v", err)
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
		remaining := limit - count
		if remaining < 0 {
			remaining = 0
		}
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
		if count > limit {
			retry := int((resetIn + time.Second - 1) / time.Second)
			if retry < 1 {
				retry = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Too many requests.", "retry_after": retry})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// challengeWriter adds the Bearer challenge to a 401.
type challengeWriter struct {
	http.ResponseWriter
}

func (c *challengeWriter) WriteHeader(code int) {
	if code == http.StatusUnauthorized && c.Header().Get("WWW-Authenticate") == "" {
		c.Header().Set("WWW-Authenticate", `Bearer realm="escalated"`)
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *challengeWriter) Write(b []byte) (int, error) { return c.ResponseWriter.Write(b) }
