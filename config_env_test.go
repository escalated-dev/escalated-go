package escalated

import (
	"net/http"
	"testing"

	"github.com/escalated-dev/escalated-go/internal/testdb"
)

// hostEnv is a host framework's own configuration, kept out of the process
// environment.
func hostEnv(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

// Every switch that falls back to an environment variable reads it through
// Config.Getenv, so a host can serve them from its own .env loader.
func TestEnvironmentSwitchesReadThroughGetenv(t *testing.T) {
	for _, key := range []string{EnvGuestRoutes, "ESCALATED_EMBED", "ESCALATED_EMBED_MODE", "ESCALATED_EMBED_PREFIX",
		"ESCALATED_EMBED_FRAME_ANCESTORS", "ESCALATED_WIDGET_ALLOWED_ORIGINS", "ESCALATED_ROLES_PERMISSIONS",
		"ESCALATED_TWO_FACTOR", "ESCALATED_TWO_FACTOR_REQUIRED", "ESCALATED_SSO", "ESCALATED_SSO_CLOCK_SKEW",
		"ESCALATED_SSO_JWT_AUDIENCE", "ESCALATED_USER_KEY_TYPE"} {
		t.Setenv(key, "")
	}
	cfg := DefaultConfig()
	cfg.DB = testdb.Open(t)
	cfg.AdminCheck = func(*http.Request) bool { return true }
	cfg.Getenv = hostEnv(map[string]string{
		EnvGuestRoutes:                     "off",
		"ESCALATED_EMBED":                  "true",
		"ESCALATED_EMBED_MODE":             "iframe",
		"ESCALATED_EMBED_PREFIX":           "/backoffice/help/",
		"ESCALATED_EMBED_FRAME_ANCESTORS":  "https://admin.example.com",
		"ESCALATED_WIDGET_ALLOWED_ORIGINS": "https://shop.example.com",
		"ESCALATED_ROLES_PERMISSIONS":      "true",
		"ESCALATED_TWO_FACTOR_REQUIRED":    "yes",
		"ESCALATED_SSO_CLOCK_SKEW":         "30",
		"ESCALATED_SSO_JWT_AUDIENCE":       "helpdesk",
	})
	esc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(esc.Close)

	if esc.Config.GuestRoutesEnabled() {
		t.Error("ESCALATED_GUEST_ROUTES=off from Getenv left the guest routes on")
	}
	embed := esc.Config.UI.Embed
	if !embed.Enabled || embed.Mode != EmbedModeIframe || embed.Prefix != "backoffice/help" ||
		len(embed.FrameAncestors) != 1 || embed.FrameAncestors[0] != "https://admin.example.com" {
		t.Errorf("embed from Getenv = %+v", embed)
	}
	if esc.Config.Widget.AllowedOrigins != "https://shop.example.com" {
		t.Errorf("widget origins = %q", esc.Config.Widget.AllowedOrigins)
	}
	if !esc.Features.RolesPermissions || esc.Features.TwoFactor || esc.Features.SSO {
		t.Errorf("features = %+v", esc.Features)
	}
	if !esc.Config.Access.TwoFactorRequiredDefault() {
		t.Error("ESCALATED_TWO_FACTOR_REQUIRED from Getenv was not read")
	}
	sso := esc.SSOOptions()
	if sso.ClockSkew().Seconds() != 30 || sso.JWTAudience != "helpdesk" {
		t.Errorf("SSO options from Getenv: skew %v, audience %q", sso.ClockSkew(), sso.JWTAudience)
	}
}

// A field set in Config wins over the environment, whichever lookup reads it.
func TestConfigFieldsWinOverGetenv(t *testing.T) {
	on := true
	cfg := DefaultConfig()
	cfg.GuestRoutes = &on
	cfg.Getenv = hostEnv(map[string]string{EnvGuestRoutes: "off"})
	if !cfg.GuestRoutesEnabled() {
		t.Fatal("Config.GuestRoutes lost to the environment")
	}
}

// Without Getenv the process environment decides, as before.
func TestWithoutGetenvTheProcessEnvironmentDecides(t *testing.T) {
	t.Setenv(EnvGuestRoutes, "false")
	if DefaultConfig().GuestRoutesEnabled() {
		t.Fatal("ESCALATED_GUEST_ROUTES=false in the process environment was ignored")
	}
}

// Migrate takes the user key type from Config.UserKeyType, else from Getenv.
func TestMigrateUsesTheConfiguredUserKeyType(t *testing.T) {
	t.Setenv("ESCALATED_USER_KEY_TYPE", "")
	db := testdb.Open(t)
	for prefix, cfg := range map[string]Config{
		"cfgkey_": {DB: db, TablePrefix: "cfgkey_", UserKeyType: "uuid"},
		"envkey_": {DB: db, TablePrefix: "envkey_", Getenv: hostEnv(map[string]string{"ESCALATED_USER_KEY_TYPE": "string"})},
	} {
		if err := Migrate(cfg); err != nil {
			t.Fatalf("%s: %v", prefix, err)
		}
		if !testdb.IsTextColumn(t, db, prefix+"tickets", "requester_id") {
			t.Errorf("%stickets.requester_id is not a string column", prefix)
		}
	}
	if err := Migrate(Config{DB: db, TablePrefix: "intkey_"}); err != nil {
		t.Fatal(err)
	}
	if testdb.IsTextColumn(t, db, "intkey_tickets", "requester_id") {
		t.Error("the default user key type is not BIGINT")
	}
}
