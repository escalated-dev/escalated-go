package access

import (
	"context"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Repeated values are looked up once, so one request stays cheap.
func TestRequiredLooksUpEachBulkStatusOnce(t *testing.T) {
	lookups := map[string]int{}
	e := &Enforcer{Status: func(_ context.Context, value any) (int, bool) {
		lookups[value.(string)]++
		return -1, true
	}}
	repeated := strings.TrimSuffix(strings.Repeat(`"waiting",`, 50), ",")
	actions := strings.TrimSuffix(strings.Repeat(`"status",`, 50), ",")
	r := httptest.NewRequest("POST", "/agent/tickets/bulk",
		strings.NewReader(`{"action":[`+actions+`],"value":[`+repeated+`,"parked"]}`))
	r.Header.Set("Content-Type", "application/json")

	if _, ok, err := e.requiredFor(r, r.Method, "/agent/tickets/bulk"); !ok || err != nil {
		t.Fatalf("required: ok=%v err=%v", ok, err)
	}
	if len(lookups) != 2 || lookups["waiting"] != 1 || lookups["parked"] != 1 {
		t.Fatalf("lookups = %v, want each status once", lookups)
	}
}

// However many different values a request repeats, only a few are looked up.
func TestRequiredStopsLookingUpStatuses(t *testing.T) {
	lookups := 0
	e := &Enforcer{Status: func(context.Context, any) (int, bool) {
		lookups++
		return -1, true
	}}
	values := make([]string, 500)
	for i := range values {
		values[i] = strconv.Quote("s" + strconv.Itoa(i))
	}
	r := httptest.NewRequest("POST", "/agent/tickets/bulk",
		strings.NewReader(`{"action":"status","value":[`+strings.Join(values, ",")+`]}`))
	r.Header.Set("Content-Type", "application/json")

	required, ok, err := e.requiredFor(r, r.Method, "/agent/tickets/bulk")
	if !ok || err != nil || !slices.Contains(required, "ticket.close") {
		t.Fatalf("required = %v, ok=%v err=%v", required, ok, err)
	}
	if lookups != maxStatusValues {
		t.Fatalf("%d lookups, want %d", lookups, maxStatusValues)
	}
}
