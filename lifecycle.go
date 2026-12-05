package escalated

import (
	"context"
	"sync"
	"time"
)

// background holds the stop functions of the runners an Escalated has
// started, so Close can stop them all.
type background struct {
	mu     sync.Mutex
	closed bool
	next   int
	stops  map[int]func()
}

// add registers stop and returns a function that runs it once and forgets
// it. After close, stop runs straight away.
func (b *background) add(stop func()) func() {
	var once sync.Once
	stopOnce := func() { once.Do(stop) }
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		stopOnce()
		return stopOnce
	}
	id := b.next
	b.next++
	if b.stops == nil {
		b.stops = map[int]func(){}
	}
	b.stops[id] = stopOnce
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.stops, id)
		b.mu.Unlock()
		stopOnce()
	}
}

// close stops every registered runner, once.
func (b *background) close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	stops := b.stops
	b.stops = nil
	b.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
}

// run starts loop in a goroutine with a context that ends when ctx does,
// when the returned function is called or when Close runs. The returned
// function waits for loop to return. After Close it starts nothing.
func (e *Escalated) run(ctx context.Context, loop func(ctx context.Context)) func() {
	e.background.mu.Lock()
	closed := e.background.closed
	e.background.mu.Unlock()
	if closed {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop(ctx)
	}()
	return e.background.add(func() {
		cancel()
		<-done
	})
}

// every runs job every interval, the first time after one interval, as run
// does.
func (e *Escalated) every(ctx context.Context, interval time.Duration, job func(ctx context.Context)) func() {
	return e.run(ctx, func(ctx context.Context) {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				job(ctx)
			}
		}
	})
}
