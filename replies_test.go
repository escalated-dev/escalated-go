package escalated

import (
	"fmt"
	"testing"
)

// NotificationConfig.Replies fields left unset read their environment
// variables through Getenv; set fields win.
func TestReplyConfigReadsTheEnvironment(t *testing.T) {
	env := hostEnv(map[string]string{
		EnvAgentEmailReplies:                   "true",
		EnvAgentEmailRepliesRequireAuth:        "false",
		EnvAgentEmailRepliesTrustedAuthservIDs: "mx.example.com, MX2.example.com",
		EnvReopenOnRequesterReply:              "resolved_only",
		EnvReopenOnAgentReply:                  "always",
		EnvStripQuotedRequesterReplies:         "1",
	})
	r := Config{Getenv: env}.replyConfig()
	if !r.AgentRepliesEnabled || r.AgentRepliesRequireAuthentication == nil || *r.AgentRepliesRequireAuthentication ||
		fmt.Sprint(r.AgentRepliesTrustedAuthservIDs) != "[mx.example.com mx2.example.com]" ||
		r.ReopenOnRequesterReply != "resolved_only" || r.ReopenOnAgentReply != "always" || !r.StripQuotedRequesterReplies {
		t.Errorf("from the environment: %+v", r)
	}

	yes := true
	cfg := Config{Getenv: env}
	cfg.Notifications.Replies.AgentRepliesRequireAuthentication = &yes
	cfg.Notifications.Replies.ReopenOnAgentReply = "never"
	r = cfg.replyConfig()
	if !*r.AgentRepliesRequireAuthentication || r.ReopenOnAgentReply != "never" {
		t.Errorf("config did not win: %+v", r)
	}

	if r := (Config{Getenv: hostEnv(nil)}).replyConfig(); r.AgentRepliesEnabled || r.AgentRepliesRequireAuthentication != nil ||
		len(r.AgentRepliesTrustedAuthservIDs) != 0 || r.ReopenOnRequesterReply != "" || r.StripQuotedRequesterReplies {
		t.Errorf("nothing set: %+v", r)
	}
}
