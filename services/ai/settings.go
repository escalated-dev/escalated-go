// Package ai is AI assist for agents: Suggest reply, Summarize and Rewrite
// on the agent ticket page, sent to a provider connection an admin adds
// (bring your own key). It follows escalated-laravel's Services\Ai; see
// docs/ai-assist.md.
//
// Ticket text is untrusted. It goes inside a <ticket> block the system
// prompt tells the model to treat as data, the model gets no tools, and the
// answer only ever reaches the agent who asked for it.
package ai

import (
	"context"
	"strconv"
	"strings"

	"github.com/escalated-dev/escalated-go/store"
)

// Features are the AI assist features an admin can switch on and off.
var Features = []string{"suggest_reply", "summarize", "rewrite"}

// SettingKeys are the ai_* admin settings, in the order the admin page shows
// them. Ports keep the same keys and defaults.
var SettingKeys = []string{
	"ai_enabled",
	"ai_default_connection_id",
	"ai_feature_suggest_reply",
	"ai_feature_summarize",
	"ai_feature_rewrite",
	"ai_instructions",
	"ai_include_internal_notes",
	"ai_include_customer_email",
	"ai_knowledge_base",
	"ai_max_output_tokens",
	"ai_temperature",
	"ai_requests_per_minute",
	"ai_log_content",
}

type settingKind int

const (
	kindBool settingKind = iota
	kindInt
	kindFloat
	kindString
	kindIntOrNull
)

type settingSpec struct {
	kind settingKind
	def  string
}

var settingSpecs = map[string]settingSpec{
	"ai_enabled":                {kindBool, "0"},
	"ai_default_connection_id":  {kindIntOrNull, ""},
	"ai_feature_suggest_reply":  {kindBool, "1"},
	"ai_feature_summarize":      {kindBool, "1"},
	"ai_feature_rewrite":        {kindBool, "1"},
	"ai_instructions":           {kindString, ""},
	"ai_include_internal_notes": {kindBool, "0"},
	"ai_include_customer_email": {kindBool, "0"},
	"ai_knowledge_base":         {kindBool, "1"},
	"ai_max_output_tokens":      {kindInt, "800"},
	"ai_temperature":            {kindFloat, "0.3"},
	"ai_requests_per_minute":    {kindInt, "10"},
	"ai_log_content":            {kindBool, "0"},
}

// noConnection is what ai_default_connection_id holds once an admin clears
// it. The settings store reads an empty value as unset, which would fall back
// to Settings.Defaults, so "none" is stored as 0.
const noConnection = "0"

// Settings reads and writes the ai_* settings. A value an admin saved wins;
// until then Defaults (keyed like the settings, "ai_enabled": "1") is the
// fallback, then the built-in default.
type Settings struct {
	Store    store.Store
	Defaults map[string]string
}

func (s *Settings) raw(ctx context.Context, key string) string {
	if s != nil && s.Store != nil {
		if v, err := s.Store.GetSetting(ctx, key); err == nil && v != "" {
			return v
		}
	}
	if s != nil {
		if v, ok := s.Defaults[key]; ok {
			return v
		}
	}
	return settingSpecs[key].def
}

// Bool reads a boolean setting.
func (s *Settings) Bool(ctx context.Context, key string) bool {
	return parseBool(s.raw(ctx, key))
}

// Int reads an integer setting.
func (s *Settings) Int(ctx context.Context, key string) int {
	v := strings.TrimSpace(s.raw(ctx, key))
	if n, err := strconv.Atoi(v); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return int(f)
	}
	n, _ := strconv.Atoi(settingSpecs[key].def)
	return n
}

// Float reads a number setting.
func (s *Settings) Float(ctx context.Context, key string) float64 {
	if f, err := strconv.ParseFloat(strings.TrimSpace(s.raw(ctx, key)), 64); err == nil {
		return f
	}
	f, _ := strconv.ParseFloat(settingSpecs[key].def, 64)
	return f
}

// String reads a text setting.
func (s *Settings) String(ctx context.Context, key string) string {
	return s.raw(ctx, key)
}

// DefaultConnectionID is ai_default_connection_id, or nil when none is chosen.
func (s *Settings) DefaultConnectionID(ctx context.Context) *int64 {
	v := strings.TrimSpace(s.raw(ctx, "ai_default_connection_id"))
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	return &id
}

// All returns every setting, typed, for the admin page.
func (s *Settings) All(ctx context.Context) map[string]any {
	out := make(map[string]any, len(SettingKeys))
	for _, key := range SettingKeys {
		switch settingSpecs[key].kind {
		case kindBool:
			out[key] = s.Bool(ctx, key)
		case kindInt:
			out[key] = s.Int(ctx, key)
		case kindFloat:
			out[key] = s.Float(ctx, key)
		case kindIntOrNull:
			if id := s.DefaultConnectionID(ctx); id != nil {
				out[key] = *id
			} else {
				out[key] = nil
			}
		default:
			out[key] = s.String(ctx, key)
		}
	}
	return out
}

// Save stores the given settings. Values are bool, int, int64, float64,
// string or nil; keys that are not ai_* settings are ignored.
func (s *Settings) Save(ctx context.Context, values map[string]any) error {
	for _, key := range SettingKeys {
		value, ok := values[key]
		if !ok {
			continue
		}
		var stored string
		switch v := value.(type) {
		case nil:
			stored = ""
		case bool:
			stored = "0"
			if v {
				stored = "1"
			}
		case int:
			stored = strconv.Itoa(v)
		case int64:
			stored = strconv.FormatInt(v, 10)
		case float64:
			stored = strconv.FormatFloat(v, 'f', -1, 64)
		case string:
			stored = v
		default:
			continue
		}
		if key == "ai_default_connection_id" && stored == "" {
			stored = noConnection
		}
		if err := s.Store.SetSetting(ctx, key, stored); err != nil {
			return err
		}
	}
	return nil
}

// Enabled reports whether AI assist is on.
func (s *Settings) Enabled(ctx context.Context) bool {
	return s.Bool(ctx, "ai_enabled")
}

// FeatureEnabled reports whether AI assist and the feature are both on.
func (s *Settings) FeatureEnabled(ctx context.Context, feature string) bool {
	known := false
	for _, f := range Features {
		if f == feature {
			known = true
		}
	}
	return known && s.Enabled(ctx) && s.Bool(ctx, "ai_feature_"+feature)
}

func parseBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}
