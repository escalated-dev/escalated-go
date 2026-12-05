package renderer

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
)

// A custom renderer gets the same props InertiaRenderer sends, without
// rendering through it.
func TestSharedPropsMatchWhatInertiaRendererSends(t *testing.T) {
	req := httptest.NewRequest("GET", "/escalated/agent", nil)
	ctx := WithShared(req.Context(), "ziggy", func() any { return map[string]any{"url": "http://x"} })
	ctx = WithShared(ctx, "escalated", func() any {
		return map[string]any{"features": map[string]any{"sso": false}, "prefix": "/escalated"}
	})
	req = req.WithContext(ctx)
	props := map[string]any{"tickets": []any{}, "escalated": map[string]any{"prefix": "/support"}}

	got := SharedProps(req, props)

	want := map[string]any{
		"tickets":   []any{},
		"ziggy":     map[string]any{"url": "http://x"},
		"escalated": map[string]any{"features": map[string]any{"sso": false}, "prefix": "/support"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SharedProps = %#v\nwant %#v", got, want)
	}
	if _, changed := props["ziggy"]; changed {
		t.Fatal("SharedProps changed the page's own props")
	}

	// The same merge InertiaRenderer applies to an Inertia visit.
	visit := req.Clone(req.Context())
	visit.Header.Set("X-Inertia", "true")
	rec := httptest.NewRecorder()
	if err := NewInertiaRenderer("").Render(rec, visit, "Escalated/Agent/Dashboard", props); err != nil {
		t.Fatal(err)
	}
	var page struct {
		Props map[string]any `json:"props"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(got)
	var roundTrip map[string]any
	_ = json.Unmarshal(encoded, &roundTrip)
	for key, value := range roundTrip {
		if !reflect.DeepEqual(page.Props[key], value) {
			t.Errorf("prop %q: InertiaRenderer sent %#v, SharedProps gave %#v", key, page.Props[key], value)
		}
	}
}

func TestSharedPropsWithNothingSharedAreThePagesOwn(t *testing.T) {
	req := httptest.NewRequest("GET", "/escalated/agent", nil)
	props := map[string]any{"a": 1}
	if got := SharedProps(req, props); !reflect.DeepEqual(got, props) {
		t.Fatalf("SharedProps = %#v, want %#v", got, props)
	}
}

func TestRootViewAndViewDataAreReadable(t *testing.T) {
	req := httptest.NewRequest("GET", "/admin/support/settings", nil)
	if RootView(req) != "" || ViewData(req) != nil {
		t.Fatal("a plain request has no root view or view data")
	}
	calls := 0
	ctx := WithRootView(req.Context(), "views/admin.html")
	ctx = WithViewData(ctx, "escalatedNavigation", func() any { calls++; return []string{"first"} })
	ctx = WithViewData(ctx, "theme", func() any { return "dark" })
	ctx = WithViewData(ctx, "escalatedNavigation", func() any { return []string{"second"} })
	req = req.WithContext(ctx)

	if got := RootView(req); got != "views/admin.html" {
		t.Fatalf("RootView = %q", got)
	}
	data := ViewData(req)
	if !reflect.DeepEqual(data["escalatedNavigation"], []string{"second"}) || data["theme"] != "dark" || len(data) != 2 {
		t.Fatalf("ViewData = %#v", data)
	}
	if calls != 1 {
		t.Fatalf("each value is computed when ViewData is called: %d calls", calls)
	}
}
