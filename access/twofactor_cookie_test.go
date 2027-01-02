package access

import (
	"net/http/httptest"
	"testing"
)

func TestInstallsUnderOnePathKeepTheirOwnPass(t *testing.T) {
	support, _ := (&TwoFactorGate{Prefix: "/support"}).passName(httptest.NewRequest("GET", "/app/support/agent/tickets", nil))
	help, _ := (&TwoFactorGate{Prefix: "/help"}).passName(httptest.NewRequest("GET", "/app/help/agent/tickets", nil))
	if support == help || !mountedPass.MatchString(support) || !mountedPass.MatchString(help) {
		t.Errorf("pass cookies: %s, %s", support, help)
	}
}
