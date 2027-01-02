package mountpath

import (
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestRoutesAreWhatTheRouterRead(t *testing.T) {
	for _, tc := range []struct {
		address string
		chi     []string
		stdlib  []string
	}{
		{"/support/admin/tags", []string{"/admin/tags"}, []string{"/admin/tags"}},
		{"/support/agent/a%20b", []string{"/agent/a b"}, []string{"/agent/a b"}},
		// chi reads an address with an escaped slash as written.
		{"/support/agent/a%2Fb", []string{"/agent/a%2Fb"}, []string{"/agent/a%2Fb"}},
		{"/support/agent/a%2F%62", []string{"/agent/a%2Fb", "/agent/a%2F%62"}, []string{"/agent/a%2Fb"}},
	} {
		r := httptest.NewRequest("GET", tc.address, nil)
		routed := r.URL.RawPath
		if routed == "" {
			routed = r.URL.Path
		}
		_, got := Routes(Chi(r, "/support", strings.TrimPrefix(routed, "/support"), "GET"), "/support")
		if !reflect.DeepEqual(got, tc.chi) {
			t.Errorf("chi %s: %q", tc.address, got)
		}
		if _, got = Routes(Stdlib(r, "/support"), "/support"); !reflect.DeepEqual(got, tc.stdlib) {
			t.Errorf("stdlib %s: %q", tc.address, got)
		}
	}
}

func TestBaseIsAlwaysAPathOnThisSite(t *testing.T) {
	for address, want := range map[string]string{
		"/support/tickets":              "",
		"/app/support/tickets":          "/app",
		"/a b/support/tickets":          "/a%20b",
		"//example.org/support/tickets": "/example.org",
		"/\\example.org/support/x":      "/%5Cexample.org",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.URL.Path, r.RequestURI = address, ""
		_, rest, _ := strings.Cut(address, "/support")
		if got := Base(Chi(r, "/support", rest, "GET").Context()); got != want {
			t.Errorf("%s: %q, want %q", address, got, want)
		}
		if got := Address(Chi(r, "/support", rest, "GET")); strings.HasPrefix(got, "//") {
			t.Errorf("%s: address %q", address, got)
		}
	}
}

func TestBaseOfARequestOutsideTheRouters(t *testing.T) {
	staff := func(route string) bool { return strings.HasPrefix(route, "/agent") }
	for address, want := range map[string]string{
		"/support/agent":               "",
		"/app/support/agent":           "/app",
		"/support/app/support/agent/1": "/support/app",
		"/app/support/two-factor":      "/app",
		"/logout":                      "",
		"/supported/agent":             "",
		"//example.org/support/agent":  "/example.org",
		"/a b/support/agent":           "/a%20b",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.URL.Path, r.RequestURI = address, ""
		if got := BaseOf(r, "/support", staff); got != want {
			t.Errorf("%s: %q, want %q", address, got, want)
		}
	}
}
