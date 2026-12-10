package email

import (
	"context"
	"log"
	"regexp"
	"strings"
)

// Setting keys of the reply-by-email options on the admin Settings page,
// stored in the settings table. Each falls back to ReplyConfig.
const (
	SettingAgentRepliesEnabled               = "agent_replies_enabled"
	SettingAgentRepliesRequireAuthentication = "agent_replies_require_authentication"
	SettingAgentRepliesAllowedDomains        = "agent_replies_allowed_domains"
	SettingAgentRepliesNotifyOnRejection     = "agent_replies_notify_on_rejection"
	SettingAgentRepliesTrustedAuthservIDs    = "agent_replies_trusted_authserv_ids"
	SettingReopenOnRequesterReply            = "reopen_on_requester_reply"
	SettingReopenOnAgentReply                = "reopen_on_agent_reply"
	SettingStripQuotedRequesterReplies       = "strip_quoted_requester_replies"
)

// AgentReplySettingKeys are the agent reply options, which also need an
// inbound secret (NotificationConfig.InboundSecret) to do anything.
var AgentReplySettingKeys = []string{
	SettingAgentRepliesEnabled,
	SettingAgentRepliesRequireAuthentication,
	SettingAgentRepliesAllowedDomains,
	SettingAgentRepliesNotifyOnRejection,
	SettingAgentRepliesTrustedAuthservIDs,
}

// ReplyHandlingSettingKeys are the options for every emailed reply.
var ReplyHandlingSettingKeys = []string{
	SettingReopenOnRequesterReply,
	SettingReopenOnAgentReply,
	SettingStripQuotedRequesterReplies,
}

// How an emailed reply changes a resolved or closed ticket.
const (
	// ReopenAlways reopens a resolved or closed ticket.
	ReopenAlways = "always"
	// ReopenResolvedOnly reopens a resolved ticket and leaves a closed one
	// closed.
	ReopenResolvedOnly = "resolved_only"
	// ReopenNever never changes the status.
	ReopenNever = "never"
)

// ReopenModes are the valid reopen values.
var ReopenModes = []string{ReopenAlways, ReopenResolvedOnly, ReopenNever}

// Kinds of emailed reply, for ReplySettings.ReopenOnReply.
const (
	ReplyKindRequester = "requester"
	ReplyKindAgent     = "agent"
)

// ReplyConfig is the configured fallback for the reply-by-email options. A
// value an admin saved on the Settings page wins over it. The zero value
// is today's behaviour: agent replies off, requester replies reopen a
// resolved or closed ticket, quoted history kept.
type ReplyConfig struct {
	// AgentRepliesEnabled lets staff answer a ticket by replying to its
	// notification email. Needs NotificationConfig.InboundSecret.
	AgentRepliesEnabled bool
	// AgentRepliesRequireAuthentication requires DMARC, or aligned SPF and
	// DKIM, to pass for an agent's reply. Nil means true.
	AgentRepliesRequireAuthentication *bool
	// AgentRepliesAllowedDomains are the sender domains agent replies may
	// come from. Empty means any domain.
	AgentRepliesAllowedDomains []string
	// AgentRepliesNotifyOnRejection emails the agent (at their stored
	// address, at most three times an hour) when their reply is rejected.
	// Nil means true.
	AgentRepliesNotifyOnRejection *bool
	// AgentRepliesTrustedAuthservIDs are the authserv-ids of your own
	// receiving mail servers, whose Authentication-Results header is
	// trusted. Empty means no header is trusted, so agent replies through
	// Postmark, Mailgun or IMAP fail sender authentication. SES verdicts do
	// not need it.
	AgentRepliesTrustedAuthservIDs []string
	// ReopenOnRequesterReply is always, resolved_only or never. Empty (or
	// an unknown value) means always.
	ReopenOnRequesterReply string
	// ReopenOnAgentReply is always, resolved_only or never. Empty (or an
	// unknown value) means never.
	ReopenOnAgentReply string
	// StripQuotedRequesterReplies cuts quoted history from a requester's
	// emailed reply. An agent's emailed reply is always cut.
	StripQuotedRequesterReplies bool
}

// SettingsGetter reads a stored setting; "" with a nil error when unset.
// store.Store satisfies it.
type SettingsGetter interface {
	GetSetting(ctx context.Context, key string) (string, error)
}

// ReplySettings reads the reply-by-email options: the stored setting
// first, then Config. A nil *ReplySettings is the zero ReplyConfig.
//
// The settings table cannot tell an empty value from a missing one, so a
// list saved empty on the Settings page falls back to Config.
type ReplySettings struct {
	Store  SettingsGetter
	Config ReplyConfig
	Logger *log.Logger
}

func (s *ReplySettings) stored(ctx context.Context, key string) (string, bool) {
	if s == nil || s.Store == nil {
		return "", false
	}
	value, err := s.Store.GetSetting(ctx, key)
	if err != nil {
		logger := s.Logger
		if logger == nil {
			logger = log.Default()
		}
		logger.Printf("escalated: reading setting %s: %v", key, err)
		return "", false
	}
	value = strings.TrimSpace(value)
	return value, value != ""
}

func (s *ReplySettings) boolean(ctx context.Context, key string, fallback bool) bool {
	if value, ok := s.stored(ctx, key); ok {
		if b, valid := ParseSettingBool(value); valid {
			return b
		}
	}
	return fallback
}

func (s *ReplySettings) config() ReplyConfig {
	if s == nil {
		return ReplyConfig{}
	}
	return s.Config
}

// AgentRepliesEnabled reports whether agent replies by email are on.
func (s *ReplySettings) AgentRepliesEnabled(ctx context.Context) bool {
	return s.boolean(ctx, SettingAgentRepliesEnabled, s.config().AgentRepliesEnabled)
}

// AgentRepliesRequireAuthentication reports whether an agent's reply must
// pass sender authentication (default true).
func (s *ReplySettings) AgentRepliesRequireAuthentication(ctx context.Context) bool {
	return s.boolean(ctx, SettingAgentRepliesRequireAuthentication, boolOr(s.config().AgentRepliesRequireAuthentication, true))
}

// AgentRepliesNotifyOnRejection reports whether a rejected agent is told
// (default true).
func (s *ReplySettings) AgentRepliesNotifyOnRejection(ctx context.Context) bool {
	return s.boolean(ctx, SettingAgentRepliesNotifyOnRejection, boolOr(s.config().AgentRepliesNotifyOnRejection, true))
}

// AgentRepliesAllowedDomains are the allowed sender domains, lower-cased.
// Empty means any.
func (s *ReplySettings) AgentRepliesAllowedDomains(ctx context.Context) []string {
	if value, ok := s.stored(ctx, SettingAgentRepliesAllowedDomains); ok {
		return ParseDomainList(value)
	}
	return ParseDomainList(strings.Join(s.config().AgentRepliesAllowedDomains, ","))
}

// TrustedAuthservIDs are the trusted Authentication-Results authserv-ids,
// lower-cased. Empty means no header is trusted.
func (s *ReplySettings) TrustedAuthservIDs(ctx context.Context) []string {
	if value, ok := s.stored(ctx, SettingAgentRepliesTrustedAuthservIDs); ok {
		return ParseDomainList(value)
	}
	return ParseDomainList(strings.Join(s.config().AgentRepliesTrustedAuthservIDs, ","))
}

// ReopenOnReply is how an emailed reply of this kind (ReplyKindRequester or
// ReplyKindAgent) changes a resolved or closed ticket.
func (s *ReplySettings) ReopenOnReply(ctx context.Context, kind string) string {
	fallback, configured, key := ReopenNever, "", SettingReopenOnAgentReply
	if kind == ReplyKindRequester {
		fallback, configured, key = ReopenAlways, s.config().ReopenOnRequesterReply, SettingReopenOnRequesterReply
	} else {
		configured = s.config().ReopenOnAgentReply
	}
	if value, ok := s.stored(ctx, key); ok && ValidReopenMode(value) {
		return value
	}
	if ValidReopenMode(configured) {
		return configured
	}
	return fallback
}

// StripQuotedRequesterReplies reports whether quoted history is cut from
// a requester's emailed reply.
func (s *ReplySettings) StripQuotedRequesterReplies(ctx context.Context) bool {
	return s.boolean(ctx, SettingStripQuotedRequesterReplies, s.config().StripQuotedRequesterReplies)
}

// ReplyMarkerEnabled reports whether notifications carry the "reply above
// this line" marker: only while something cuts at it, so mail is unchanged
// for installs that use neither option.
func (s *ReplySettings) ReplyMarkerEnabled(ctx context.Context) bool {
	return s.AgentRepliesEnabled(ctx) || s.StripQuotedRequesterReplies(ctx)
}

// ValidReopenMode reports whether value is always, resolved_only or never.
func ValidReopenMode(value string) bool {
	return containsString(ReopenModes, value)
}

// ParseSettingBool reads a stored boolean ("1", "true", "0", "false", ...).
func ParseSettingBool(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	}
	return false, false
}

var domainListSeparator = regexp.MustCompile(`[\s,;]+`)

// ParseDomainList splits a list of domains or host names separated by
// commas, semicolons, spaces or new lines, lower-cases them and drops
// duplicates and leading "@" or trailing dots.
func ParseDomainList(value string) []string {
	out := []string{}
	for _, item := range domainListSeparator.Split(value, -1) {
		item = strings.ToLower(strings.Trim(item, " \t\n\r\x00\x0B@."))
		if item != "" && !containsString(out, item) {
			out = append(out, item)
		}
	}
	return out
}

func boolOr(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}
