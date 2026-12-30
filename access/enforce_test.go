package access

import (
	"context"
	"net/http/httptest"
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

	if _, ok, err := e.required(r, "/agent/tickets/bulk"); !ok || err != nil {
		t.Fatalf("required: ok=%v err=%v", ok, err)
	}
	if len(lookups) != 2 || lookups["waiting"] != 1 || lookups["parked"] != 1 {
		t.Fatalf("lookups = %v, want each status once", lookups)
	}
}
