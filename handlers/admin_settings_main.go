package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/escalated-dev/escalated-go/internal/mountpath"
	"github.com/escalated-dev/escalated-go/services/email"
)

// The main admin Settings page, as escalated-laravel's SettingsController:
// Escalated/Admin/Settings with settings and supported_settings. The page
// lists every control Laravel has; supported_settings names the ones this
// package stores and honours, so the page hides the rest and the save ignores
// any other key:
//
//   - knowledge_base_enabled and knowledge_base_public, which the widget
//     reads (KBSettingsFromStore);
//   - widget_allowed_origins, the sites that may embed the widget (also
//     saved through PUT /admin/settings/widget);
//   - the reply-by-email options (email.ReplyHandlingSettingKeys, and
//     email.AgentReplySettingKeys while an inbound secret is set), when the
//     router sets Replies. See docs/agent-email-replies.md.
//
// Guest tickets, attachments, reference prefix, inbound mail and the widget's
// appearance come from Config here, not from the settings table.
var supportedMainSettings = []string{SettingKnowledgeBaseEnabled, SettingKnowledgeBasePublic, WidgetAllowedOriginsSetting}

// SettingTwoFactorRequired is the runtime "require two-factor" setting
// (escalated-laravel's two_factor_required). It is offered and saved only
// while two-factor is on; Admin/Settings/TwoFactor posts it alone.
const SettingTwoFactorRequired = "two_factor_required"

func (h *AdminHandler) supportedSettings() []string {
	keys := append([]string{}, supportedMainSettings...)
	if h.TwoFactorRequired != nil {
		keys = append(keys, SettingTwoFactorRequired)
	}
	return append(keys, h.replyKeys()...)
}

// replyKeys are the reply-by-email settings this page offers: the reopen
// and quoted-history options, and the agent reply options only while an
// inbound secret is set (the agent addresses are signed with it).
func (h *AdminHandler) replyKeys() []string {
	if h.Replies == nil {
		return nil
	}
	if !h.InboundSecretSet {
		return email.ReplyHandlingSettingKeys
	}
	return append(append([]string{}, email.AgentReplySettingKeys...), email.ReplyHandlingSettingKeys...)
}

// agentRepliesNotice explains why the agent reply switch is missing.
func (h *AdminHandler) agentRepliesNotice() any {
	if h.Replies == nil || h.InboundSecretSet {
		return nil
	}
	return "Agent replies by email need a signing secret. Set Config.Notifications.InboundSecret in the application config to turn them on here."
}

func (h *AdminHandler) replySettings(ctx context.Context, settings map[string]any) {
	r := h.Replies
	if r == nil {
		return
	}
	settings[email.SettingReopenOnRequesterReply] = r.ReopenOnReply(ctx, email.ReplyKindRequester)
	settings[email.SettingReopenOnAgentReply] = r.ReopenOnReply(ctx, email.ReplyKindAgent)
	settings[email.SettingStripQuotedRequesterReplies] = r.StripQuotedRequesterReplies(ctx)
	if !h.InboundSecretSet {
		return
	}
	settings[email.SettingAgentRepliesEnabled] = r.AgentRepliesEnabled(ctx)
	settings[email.SettingAgentRepliesRequireAuthentication] = r.AgentRepliesRequireAuthentication(ctx)
	settings[email.SettingAgentRepliesAllowedDomains] = strings.Join(r.AgentRepliesAllowedDomains(ctx), ", ")
	settings[email.SettingAgentRepliesNotifyOnRejection] = r.AgentRepliesNotifyOnRejection(ctx)
	settings[email.SettingAgentRepliesTrustedAuthservIDs] = strings.Join(r.TrustedAuthservIDs(ctx), ", ")
}

var (
	domainNamePattern = regexp.MustCompile(`^([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9-]{2,63}$`)
	authservIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,251}[a-z0-9])?$`)
)

// replyValues validates the posted reply-by-email options. Each is
// optional: a key left out keeps its stored value.
func (h *AdminHandler) replyValues(in url.Values, errs map[string]string) [][2]string {
	var values [][2]string
	offered := map[string]bool{}
	for _, key := range h.replyKeys() {
		offered[key] = true
	}
	given := func(key string) bool {
		_, ok := in[key]
		return ok && offered[key]
	}
	for _, key := range []string{email.SettingAgentRepliesEnabled, email.SettingAgentRepliesRequireAuthentication, email.SettingAgentRepliesNotifyOnRejection, email.SettingStripQuotedRequesterReplies} {
		if !given(key) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(in.Get(key))) {
		case "true", "1":
			values = append(values, [2]string{key, "1"})
		case "false", "0":
			values = append(values, [2]string{key, "0"})
		default:
			errs[key] = "The " + strings.ReplaceAll(key, "_", " ") + " field must be true or false."
		}
	}
	for _, key := range []string{email.SettingReopenOnRequesterReply, email.SettingReopenOnAgentReply} {
		if !given(key) {
			continue
		}
		if value := strings.TrimSpace(in.Get(key)); email.ValidReopenMode(value) {
			values = append(values, [2]string{key, value})
		} else {
			errs[key] = "The selected " + strings.ReplaceAll(key, "_", " ") + " is invalid."
		}
	}
	lists := []struct {
		key     string
		pattern *regexp.Regexp
		message string
	}{
		{email.SettingAgentRepliesAllowedDomains, domainNamePattern, "%q is not a domain name."},
		{email.SettingAgentRepliesTrustedAuthservIDs, authservIDPattern, "%q is not a mail server name."},
	}
	for _, list := range lists {
		if !given(list.key) {
			continue
		}
		raw := in.Get(list.key)
		if len(raw) > 2000 {
			errs[list.key] = "The " + strings.ReplaceAll(list.key, "_", " ") + " field must not be greater than 2000 characters."
			continue
		}
		items := email.ParseDomainList(raw)
		bad := ""
		for _, item := range items {
			if len(item) > 253 || !list.pattern.MatchString(item) {
				bad = item
				break
			}
		}
		if bad != "" {
			errs[list.key] = fmt.Sprintf(list.message, bad)
			continue
		}
		values = append(values, [2]string{list.key, strings.Join(items, ", ")})
	}
	return values
}

func (h *AdminHandler) mainSettings(ctx context.Context) (map[string]any, error) {
	kb := KBSettingsFromStore(ctx, h.store)
	origins, err := h.store.GetSetting(ctx, WidgetAllowedOriginsSetting)
	if err != nil {
		return nil, err
	}
	settings := map[string]any{
		SettingKnowledgeBaseEnabled: kb.KnowledgeBaseEnabled,
		SettingKnowledgeBasePublic:  kb.Public,
		WidgetAllowedOriginsSetting: origins,
	}
	if h.TwoFactorRequired != nil {
		settings[SettingTwoFactorRequired] = h.TwoFactorRequired(ctx)
	}
	h.replySettings(ctx, settings)
	return settings, nil
}

// SettingsPage handles GET /admin/settings (escalated.admin.settings).
func (h *AdminHandler) SettingsPage(w http.ResponseWriter, r *http.Request) {
	h.settingsPage(w, r, nil)
}

func (h *AdminHandler) settingsPage(w http.ResponseWriter, r *http.Request, errs map[string]string) {
	settings, err := h.mainSettings(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	props := map[string]any{
		"settings":           settings,
		"supported_settings": h.supportedSettings(),
		// Settings that have a page of their own, linked from this one.
		"setting_pages": h.settingPages(r),
	}
	if h.Scheduler != nil {
		props["scheduler"] = h.Scheduler(r.Context())
	}
	if h.Replies != nil {
		props["agent_replies_notice"] = h.agentRepliesNotice()
	}
	h.renderSettingsPage(w, r, "Escalated/Admin/Settings", props, errs)
}

// UpdateSettings handles POST /admin/settings (escalated.admin.settings.update).
// Each supported key is optional, as Laravel's `sometimes` rules: a key left
// out keeps its stored value.
func (h *AdminHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	in, err := readInput(r)
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	errs := map[string]string{}
	var values [][2]string
	booleans := []string{SettingKnowledgeBaseEnabled, SettingKnowledgeBasePublic}
	if h.TwoFactorRequired != nil {
		booleans = append(booleans, SettingTwoFactorRequired)
	}
	for _, key := range booleans {
		if _, given := in[key]; !given {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(in.Get(key))) {
		case "true", "1":
			values = append(values, [2]string{key, "1"})
		case "false", "0":
			values = append(values, [2]string{key, "0"})
		default:
			errs[key] = "The " + strings.ReplaceAll(key, "_", " ") + " field must be true or false."
		}
	}
	if _, given := in[WidgetAllowedOriginsSetting]; given {
		origins := strings.TrimSpace(in.Get(WidgetAllowedOriginsSetting))
		if len([]rune(origins)) > 5000 {
			errs[WidgetAllowedOriginsSetting] = "The widget allowed origins field must not be greater than 5000 characters."
		} else if _, invalid := ParseWidgetOrigins(origins); len(invalid) > 0 {
			errs[WidgetAllowedOriginsSetting] = "Each allowed origin must look like https://shop.example.com or https://*.example.com (no path, no bare *). Invalid: " + strings.Join(invalid, ", ")
		} else {
			values = append(values, [2]string{WidgetAllowedOriginsSetting, origins})
		}
	}
	values = append(values, h.replyValues(in, errs)...)
	if len(errs) > 0 {
		validationErrors(w, r, errs, func(errs map[string]string) { h.settingsPage(w, r, errs) })
		return
	}

	if !h.saveSettings(w, r.Context(), values) {
		return
	}
	h.settingsSaved(w, r, "/settings", func() (any, error) { return h.mainSettings(r.Context()) })
}

// settingPages are the settings pages of their own the main settings page
// links to: {key, label, description, url}.
func (h *AdminHandler) settingPages(r *http.Request) []map[string]any {
	return []map[string]any{{
		"key":         "mcp",
		"label":       "MCP server",
		"description": "Let agents connect AI assistants such as Claude, Cursor or VS Code to work tickets as themselves.",
		"url":         mountpath.Base(r.Context()) + mcpPrefix(h.RoutePrefix) + "/admin/settings/mcp",
	}}
}
