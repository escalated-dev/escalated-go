package handlers

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/escalated-dev/escalated-go/internal/mountpath"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

// ExtensionHandler shares the host's session and the normal API token store.
type ExtensionHandler struct {
	Pages                  PageSupport
	Tokens                 *services.APITokenService
	Owner                  APITokenOwnerFunc
	Quota                  MCPRateLimitStore
	Staff                  func(*http.Request) bool
	Login, Version, Origin string
}

var extensionURI = regexp.MustCompile(`^https://([a-p]{32})\.chromiumapp\.org/$`)
var extensionChallenge = regexp.MustCompile(`^[a-zA-Z0-9_-]{43}$`)

type consentKey struct{}

func extensionInput(w http.ResponseWriter, r *http.Request) map[string]string {
	data := map[string]string{}
	if r.Method != "GET" {
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var raw map[string]any
			if json.NewDecoder(r.Body).Decode(&raw) != nil {
				return nil
			}
			for k, v := range raw {
				if s, ok := v.(string); ok {
					data[k] = s
				}
			}
			return data
		}
		if r.ParseForm() != nil {
			return nil
		}
	}
	values := r.PostForm
	if r.Method == "GET" {
		values = r.URL.Query()
	}
	for k, v := range values {
		if len(v) == 1 {
			data[k] = v[0]
		}
	}
	return data
}

// address is the request's own, in the form of PageSupport.path.
func address(r *http.Request) string { return mountpath.Base(r.Context()) + mountpath.Path(r) }

// Protect validates the callback before any login or two-factor redirect.
// Inertia sends X-XSRF-TOKEN from its same-origin cookie on writes.
func (h *ExtensionHandler) Protect(next http.Handler) http.Handler {
	if h == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(address(r), h.Pages.path(r, "/agent/"))
		connect := path == "connect-extension" || path == "connect-extension/approve" || path == "connect-extension/deny"
		if !connect && path != "browser-extensions" && !strings.HasPrefix(path, "browser-extensions/") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if connect {
			data := extensionInput(w, r)
			if !extensionURI.MatchString(data["redirect_uri"]) {
				http.Error(w, "Invalid extension redirect.", http.StatusBadRequest)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), consentKey{}, data))
		}
		cookie, err := r.Cookie("XSRF-TOKEN")
		if r.Method != "GET" {
			if err != nil || cookie.Value == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.Header.Get("X-XSRF-TOKEN"))) != 1 || http.NewCrossOriginProtection().Check(r) != nil {
				http.Error(w, "Invalid CSRF token.", http.StatusForbidden)
				return
			}
		}
		if h.Pages.currentUser(r).Empty() {
			login := "/" + strings.TrimLeft(h.Login, "/")
			if login == "/" {
				login = "/login"
			}
			http.Redirect(w, r, login+"?return_to="+url.QueryEscape(mountpath.RequestURI(r)), http.StatusFound)
			return
		}
		if !h.Staff(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if r.Method == "GET" && (err != nil || cookie.Value == "") {
			http.SetCookie(w, &http.Cookie{Name: "XSRF-TOKEN", Value: rand.Text(), Path: "/", Secure: r.TLS != nil || strings.HasPrefix(h.Origin, "https://"), SameSite: http.SameSiteLaxMode})
		}
		next.ServeHTTP(w, r)
	})
}

func (h *ExtensionHandler) Consent(w http.ResponseWriter, r *http.Request) {
	data, ok := r.Context().Value(consentKey{}).(map[string]string)
	if !ok {
		http.Error(w, "Invalid request.", http.StatusBadRequest)
		return
	}
	uri, state, challenge := data["redirect_uri"], data["state"], data["code_challenge"]
	id := extensionURI.FindStringSubmatch(uri)[1]
	back := func(key, value string) {
		args := url.Values{key: {value}}
		if state != "" {
			args.Set("state", state)
		}
		target := uri + "?" + args.Encode()
		if r.Header.Get("X-Inertia") != "" {
			w.Header().Set("X-Inertia-Location", target)
			w.WriteHeader(http.StatusConflict)
			return
		}
		http.Redirect(w, r, target, http.StatusFound)
	}
	if state == "" || !extensionChallenge.MatchString(challenge) || data["code_challenge_method"] != "S256" {
		back("error", "invalid_request")
		return
	}
	name := []rune(data["client_name"])
	client := string(name[:min(len(name), 64)])
	page := h.Pages.path(r, "/agent/connect-extension")
	if r.Method == "GET" {
		h.Pages.render(w, r, "Escalated/Agent/ConnectExtension", map[string]any{
			"extension_id": id, "origin_host": id + ".chromiumapp.org", "client_name": client, "approve_url": page + "/approve", "deny_url": page + "/deny",
			"params": map[string]string{"client_name": client, "redirect_uri": uri, "state": state, "code_challenge": challenge, "code_challenge_method": "S256"},
		}, nil)
		return
	}
	if address(r) == page+"/deny" {
		back("error", "access_denied")
		return
	}
	if address(r) != page+"/approve" {
		http.NotFound(w, r)
		return
	}
	code, err := h.Tokens.ApproveExtension(r.Context(), h.Pages.currentUser(r), challenge, uri, id, client)
	if err != nil {
		http.Error(w, "Could not issue code.", http.StatusInternalServerError)
		return
	}
	back("code", code)
}

func (h *ExtensionHandler) Manage(w http.ResponseWriter, r *http.Request) {
	user := h.Pages.currentUser(r)
	path := h.Pages.path(r, "/agent/browser-extensions")
	if r.Method == "DELETE" {
		id, err := strconv.ParseInt(pathParam(r, "id"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		token, err := h.Tokens.Get(r.Context(), id)
		if err != nil {
			http.Error(w, "Token unavailable.", http.StatusInternalServerError)
			return
		}
		if token == nil || token.UserID != user || token.Kind != models.APITokenKindExtension {
			http.NotFound(w, r)
			return
		}
		if _, err = h.Tokens.Delete(r.Context(), id); err != nil {
			http.Error(w, "Unable to revoke.", http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, path, http.StatusSeeOther)
		return
	}
	tokens, err := h.Tokens.ListOwned(r.Context(), user, models.APITokenKindExtension)
	if err != nil {
		http.Error(w, "Unable to list tokens.", http.StatusInternalServerError)
		return
	}
	rows := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		rows = append(rows, map[string]any{"id": t.ID, "name": t.Name, "extension_id": t.ExtensionID, "created_at": t.CreatedAt, "last_used_at": t.LastUsedAt, "expires_at": t.ExpiresAt})
	}
	h.Pages.render(w, r, "Escalated/Agent/BrowserExtensions", map[string]any{"tokens": rows, "revoke_url_template": path + "/__ID__"}, nil)
}

func (h *ExtensionHandler) limit(w http.ResponseWriter, r *http.Request, key string, limit int) bool {
	w.Header().Set("Cache-Control", "no-store")
	used, left, err := h.Quota.Hit(r.Context(), "extension:"+key+":"+clientIP(r), time.Minute)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return false
	}
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(max(0, limit-used)))
	if used <= limit {
		return true
	}
	retry := max(1, int((left+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Too many requests.", "retry_after": retry})
	return false
}

func (h *ExtensionHandler) Meta(w http.ResponseWriter, r *http.Request) {
	vary := append(w.Header().Values("Vary"), "Authorization")
	w.Header().Set("Vary", strings.Join(vary, ", "))
	if !h.limit(w, r, "meta", 60) {
		return
	}
	origin := strings.TrimRight(h.Origin, "/")
	base, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(base.Host, r.Host) || base.User != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Path != "" || base.RawQuery != "" || base.Fragment != "" {
		origin = absoluteURL(r, "")
	}
	data := map[string]any{"api_version": "1.0", "backend": "go", "features": []string{"tickets.create", "tickets.updated_since", "tickets.open_filter", "tickets.last_customer_reply_at", "tickets.macro", "macros", "canned_responses", "auth.exchange", "auth.revoke"},
		"connect_url": origin + h.Pages.path(r, "/agent/connect-extension"), "web_url_template": origin + h.Pages.path(r, "/agent/tickets/{reference}")}
	token, err := h.Tokens.FindByPlainText(r.Context(), bearerToken(r))
	if err != nil {
		http.Error(w, "Unavailable", http.StatusInternalServerError)
		return
	}
	if token != nil && !token.IsExpired(time.Now()) && token.Kind != models.APITokenKindMCP {
		owner, err := h.Owner(r.Context(), token.UserID)
		if err == nil && owner.staff() {
			data["backend_version"] = h.Version
		}
	}
	writeJSON(w, http.StatusOK, data)
}

func (h *ExtensionHandler) Exchange(w http.ResponseWriter, r *http.Request) {
	if !h.limit(w, r, "exchange", 10) {
		return
	}
	data := extensionInput(w, r)
	for _, key := range []string{"code", "code_verifier", "redirect_uri"} {
		if _, ok := data[key]; !ok {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Invalid request.", "errors": map[string][]string{key: {"A string is required."}}})
			return
		}
	}
	ctx := r.Context()
	plain, user, err := h.Tokens.ExchangeExtension(ctx, data["code"], data["redirect_uri"], data["code_verifier"], func(id models.UserID) (bool, error) {
		owner, err := h.Owner(ctx, id)
		return owner.staff(), err
	})
	if err != nil {
		http.Error(w, "Unable to issue token.", http.StatusInternalServerError)
		return
	}
	if plain == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Invalid or expired code."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": plain, "token_type": "Bearer", "expires_at": nil, "user": map[string]any{"id": user, "name": h.Pages.Users.name(ctx, user), "email": h.Pages.Users.email(ctx, user)}})
}

func (h *ExtensionHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	if !h.limit(w, r, "revoke", 60) {
		return
	}
	token, err := h.Tokens.FindByPlainText(r.Context(), bearerToken(r))
	if err != nil {
		http.Error(w, "Unavailable", http.StatusInternalServerError)
		return
	}
	if token == nil || token.IsExpired(time.Now()) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Unauthenticated."})
		return
	}
	if token.Kind == models.APITokenKindMCP {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "This token only works with the MCP endpoint."})
		return
	}
	if _, err = h.Tokens.Delete(r.Context(), token.ID); err != nil {
		http.Error(w, "Unable to revoke.", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
