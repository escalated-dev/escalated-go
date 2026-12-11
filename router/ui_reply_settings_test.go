package router_test

import (
	"fmt"
	"net/http"
	"testing"

	escalated "github.com/escalated-dev/escalated-go"
)

// The reply-by-email options on the admin Settings page (escalated-laravel's
// AgentReplySettingsTest): stored in the settings table, config as the
// fallback, offered as the shared page expects.

var agentReplyKeys = []string{
	"agent_replies_enabled", "agent_replies_require_authentication",
	"agent_replies_allowed_domains", "agent_replies_notify_on_rejection",
	"agent_replies_trusted_authserv_ids",
}

var replyHandlingKeys = []string{"reopen_on_requester_reply", "reopen_on_agent_reply", "strip_quoted_requester_replies"}

func supports(supported []any, key string) bool {
	for _, k := range supported {
		if k == key {
			return true
		}
	}
	return false
}

func TestReplySettingsShowConfigValuesUntilSaved(t *testing.T) {
	f := newUIFixture(t, func(cfg *escalated.Config) {
		cfg.Notifications.InboundSecret = "secret"
		cfg.Notifications.Replies.AgentRepliesEnabled = true
		cfg.Notifications.Replies.AgentRepliesAllowedDomains = []string{"Example.com", "corp.example.net"}
		cfg.Notifications.Replies.AgentRepliesTrustedAuthservIDs = []string{"mx.example.com"}
		cfg.Notifications.Replies.ReopenOnRequesterReply = "resolved_only"
	})
	h := f.mounts()["chi"]
	path := "/escalated/admin/settings"

	page := visit(t, h, path, uiAgent, "admin")
	settings := obj(t, page.Props, "settings")
	want := map[string]any{
		"agent_replies_enabled":                true,
		"agent_replies_require_authentication": true,
		"agent_replies_allowed_domains":        "example.com, corp.example.net",
		"agent_replies_notify_on_rejection":    true,
		"agent_replies_trusted_authserv_ids":   "mx.example.com",
		"reopen_on_requester_reply":            "resolved_only",
		"reopen_on_agent_reply":                "never",
		"strip_quoted_requester_replies":       false,
	}
	for key, value := range want {
		if settings[key] != value {
			t.Errorf("%s = %#v, want %#v", key, settings[key], value)
		}
	}
	if notice, set := page.Props["agent_replies_notice"]; !set || notice != nil {
		t.Errorf("agent_replies_notice %#v", notice)
	}
	supported := list(t, page.Props, "supported_settings")
	for _, key := range append(append([]string{}, agentReplyKeys...), replyHandlingKeys...) {
		if !supports(supported, key) {
			t.Errorf("%s not supported", key)
		}
	}
}

func TestReplySettingsSaveAndWinOverConfig(t *testing.T) {
	f := newUIFixture(t, func(cfg *escalated.Config) { cfg.Notifications.InboundSecret = "secret" })
	h := f.mounts()["chi"]
	path := "/escalated/admin/settings"

	wantRedirect(t, pageJSON(h, http.MethodPost, path, `{
		"agent_replies_enabled": true,
		"agent_replies_require_authentication": false,
		"agent_replies_allowed_domains": " Example.com;\ncorp.example.net ",
		"agent_replies_notify_on_rejection": false,
		"agent_replies_trusted_authserv_ids": "MX.Example.com,  mx2.example.com",
		"reopen_on_requester_reply": "never",
		"reopen_on_agent_reply": "resolved_only",
		"strip_quoted_requester_replies": true
	}`), "save", path)
	stored := map[string]string{
		"agent_replies_enabled":                "1",
		"agent_replies_require_authentication": "0",
		"agent_replies_allowed_domains":        "example.com, corp.example.net",
		"agent_replies_notify_on_rejection":    "0",
		"agent_replies_trusted_authserv_ids":   "mx.example.com, mx2.example.com",
		"reopen_on_requester_reply":            "never",
		"reopen_on_agent_reply":                "resolved_only",
		"strip_quoted_requester_replies":       "1",
	}
	for key, value := range stored {
		if got := f.setting(t, key); got != value {
			t.Errorf("stored %s = %q, want %q", key, got, value)
		}
	}
	ctx := t.Context()
	r := f.esc.ReplySettings()
	if !r.AgentRepliesEnabled(ctx) || r.AgentRepliesRequireAuthentication(ctx) || r.AgentRepliesNotifyOnRejection(ctx) ||
		fmt.Sprint(r.TrustedAuthservIDs(ctx)) != "[mx.example.com mx2.example.com]" ||
		r.ReopenOnReply(ctx, "requester") != "never" || r.ReopenOnReply(ctx, "agent") != "resolved_only" || !r.StripQuotedRequesterReplies(ctx) {
		t.Error("the saved values are not what the service reads")
	}
}

func TestReplySettingsRefuseBadValues(t *testing.T) {
	f := newUIFixture(t, func(cfg *escalated.Config) { cfg.Notifications.InboundSecret = "secret" })
	h := f.mounts()["chi"]
	path := "/escalated/admin/settings"
	for _, c := range []struct{ field, body string }{
		{"reopen_on_agent_reply", `{"reopen_on_agent_reply": "sometimes"}`},
		{"agent_replies_allowed_domains", `{"agent_replies_allowed_domains": "example.com, not a domain"}`},
		{"agent_replies_trusted_authserv_ids", `{"agent_replies_trusted_authserv_ids": "mx.example.com, mx/evil"}`},
	} {
		wantPageErrors(t, pageJSON(h, http.MethodPost, path, c.body), c.field, "Escalated/Admin/Settings", c.field)
	}
	if f.setting(t, "reopen_on_agent_reply") != "" {
		t.Error("a refused save stored a value")
	}
}

func TestReplySettingsHideAgentRepliesWithoutAnInboundSecret(t *testing.T) {
	f := newUIFixture(t)
	h := f.mounts()["chi"]
	path := "/escalated/admin/settings"
	page := visit(t, h, path, uiAgent, "admin")
	notice, _ := page.Props["agent_replies_notice"].(string)
	if notice == "" {
		t.Error("no agent_replies_notice")
	}
	supported := list(t, page.Props, "supported_settings")
	for _, key := range agentReplyKeys {
		if supports(supported, key) {
			t.Errorf("%s offered without a secret", key)
		}
	}
	for _, key := range replyHandlingKeys {
		if !supports(supported, key) {
			t.Errorf("%s not offered", key)
		}
	}
	// A posted agent reply key is ignored.
	wantRedirect(t, pageJSON(h, http.MethodPost, path, `{"agent_replies_enabled": true}`), "ignored key", path)
	if f.setting(t, "agent_replies_enabled") != "" {
		t.Error("an agent reply key was stored without a secret")
	}
}
