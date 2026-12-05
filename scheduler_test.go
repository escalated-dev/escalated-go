package escalated

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services"
)

func newSchedulerTestInstance(t *testing.T, configure ...func(*Config)) *Escalated {
	t.Helper()
	cfg := DefaultConfig()
	cfg.DB = testdb.Open(t)
	for _, c := range configure {
		c(&cfg)
	}
	esc, err := New(cfg)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	t.Cleanup(esc.Close)
	return esc
}

func TestCheckSLARecordsTheSchedulerHeartbeat(t *testing.T) {
	esc := newSchedulerTestInstance(t)
	ctx := context.Background()

	before := esc.SchedulerStatus(ctx)
	if before == nil || before.Healthy || before.LastRunAt != nil {
		t.Fatalf("before any SLA check: %+v", before)
	}
	if len(before.Commands) == 0 {
		t.Fatal("an unhealthy status must name the jobs to schedule")
	}

	if _, _, err := esc.CheckSLA(ctx, 0); err != nil {
		t.Fatalf("check sla: %v", err)
	}
	raw, err := esc.Store.GetSetting(ctx, services.SchedulerHeartbeatSetting)
	if err != nil || raw == "" {
		t.Fatalf("heartbeat %q, %v", raw, err)
	}
	after := esc.SchedulerStatus(ctx)
	if after == nil || !after.Healthy || after.LastRunAt == nil {
		t.Fatalf("after an SLA check: %+v", after)
	}

	// Sixteen minutes without a run: unhealthy again.
	stale := time.Now().Add(-16 * time.Minute).UTC().Format(time.RFC3339)
	if err := esc.Store.SetSetting(ctx, services.SchedulerHeartbeatSetting, stale); err != nil {
		t.Fatal(err)
	}
	if got := esc.SchedulerStatus(ctx); got == nil || got.Healthy {
		t.Fatalf("stale heartbeat: %+v", got)
	}
}

func TestStartSchedulerRunsTheRecurringJobs(t *testing.T) {
	esc := newSchedulerTestInstance(t)
	ctx := context.Background()

	stop := esc.startScheduler(ctx, 10*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if status := esc.SchedulerStatus(ctx); status != nil && status.Healthy {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("the scheduler never ran the SLA check")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
}

func TestSchedulingAutoStartIsOptIn(t *testing.T) {
	off := newSchedulerTestInstance(t)
	if off.running() != 0 {
		t.Fatal("the scheduler started without Config.Scheduling.AutoStart")
	}

	on := newSchedulerTestInstance(t, func(c *Config) { c.Scheduling.AutoStart = true })
	if on.running() != 1 {
		t.Fatal("Config.Scheduling.AutoStart did not start the scheduler")
	}
	// Every job runs once straight away, so the heartbeat appears.
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if status := on.SchedulerStatus(ctx); status != nil && status.Healthy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the auto-started scheduler never ran the SLA check")
		}
		time.Sleep(10 * time.Millisecond)
	}
	on.Close()
	if on.running() != 0 {
		t.Fatal("Close left the scheduler running")
	}
}

type schedulerCtxKey struct{}

type schedulerCtxMailer struct {
	mu     sync.Mutex
	values []any
}

func (m *schedulerCtxMailer) SendMail(ctx context.Context, _ services.Mail) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values = append(m.values, ctx.Value(schedulerCtxKey{}))
	return nil
}

// A scheduled job's notifications run under the context the host's
// scheduler passed: RunEscalations' escalate action emails the assignee with
// it.
func TestRunEscalationsSendsUnderTheSchedulersContext(t *testing.T) {
	mailer := &schedulerCtxMailer{}
	esc := newSchedulerTestInstance(t, func(c *Config) {
		c.Mailer = mailer
		c.Notifications.Sync = true
		c.UserEmail = func(context.Context, models.UserID) (string, error) { return "agent@example.com", nil }
	})
	ctx := context.WithValue(context.Background(), schedulerCtxKey{}, "scheduler")
	agent := models.UserID("2")
	tk, err := esc.NewTicketService().Create(context.Background(), services.CreateTicketInput{Subject: "Down", Description: "All of it"})
	if err != nil {
		t.Fatal(err)
	}
	if err := esc.NewTicketService().Assign(context.Background(), tk.ID, agent, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sqldialect.ExecInsert(esc.Config.DB, `INSERT INTO escalated_escalation_rules (name, conditions, actions, is_active) VALUES (?, ?, ?, TRUE)`,
		"escalate everything", `[]`, `[{"type":"escalate"}]`); err != nil {
		t.Fatal(err)
	}
	mailer.mu.Lock()
	mailer.values = nil
	mailer.mu.Unlock()

	if _, err := esc.RunEscalations(ctx); err != nil {
		t.Fatal(err)
	}
	mailer.mu.Lock()
	defer mailer.mu.Unlock()
	if len(mailer.values) == 0 {
		t.Fatal("the escalation sent no email")
	}
	for _, v := range mailer.values {
		if v != "scheduler" {
			t.Fatalf("an escalation email went out without the scheduler's context: %v", mailer.values)
		}
	}
}
