package escalated

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

)

// running is the number of background runners Close would stop.
func (e *Escalated) running() int {
	e.background.mu.Lock()
	defer e.background.mu.Unlock()
	return len(e.background.stops)
}

// Close stops every runner the Start* methods started, waits for them, and
// is safe to call again and from several goroutines.
func TestCloseStopsEveryRunnerAndIsIdempotent(t *testing.T) {
	esc := newSchedulerTestInstance(t, func(c *Config) { c.Scheduling.AutoStart = true })
	ctx := context.Background()
	esc.StartSLAChecker(ctx, time.Hour)
	esc.StartPluginCron(ctx)
	esc.StartRetentionPurger(ctx, time.Hour)
	esc.StartNewsletterDispatcher(ctx)
	stopped := esc.StartSLAChecker(ctx, time.Hour)
	stopped()
	stopped() // a stop function is safe to call twice

	if got := esc.running(); got != 5 {
		t.Fatalf("%d runners registered, want 5 (scheduler, SLA checker, plugin cron, purger, newsletters)", got)
	}

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			esc.Close()
		}()
	}
	wg.Wait()
	esc.Close()

	if got := esc.running(); got != 0 {
		t.Fatalf("%d runners still registered after Close", got)
	}
	// Nothing starts once the instance is closed.
	esc.StartSLAChecker(ctx, time.Millisecond)()
	if got := esc.running(); got != 0 {
		t.Fatalf("a runner started after Close: %d", got)
	}
}

// A runner's own stop function waits for its goroutine to return.
func TestARunnersStopWaitsForItToReturn(t *testing.T) {
	esc := newSchedulerTestInstance(t)
	var returned atomic.Bool
	stop := esc.run(context.Background(), func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		returned.Store(true)
	})
	stop()
	if !returned.Load() {
		t.Fatal("stop returned before the runner did")
	}
	esc.Close()
}
