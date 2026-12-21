package service

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
)

func mkEvents(n int) []*events.Event {
	out := make([]*events.Event, n)
	for i := range out {
		out[i] = &events.Event{}
	}
	return out
}

func TestEventBatcher_SizeTriggerReleasesAllWaiters(t *testing.T) {
	var calls int32
	b := newEventBatcher(100, maxFlushMillis, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		atomic.AddInt32(&calls, 1)
		return nil
	}, nil)
	defer b.Close()

	// Size trigger fires before the ticker.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.Enqueue(context.Background(), mkEvents(10)); err != nil {
				t.Errorf("expected nil, got %v", err)
			}
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 publish call, got %d", got)
	}
}

func TestEventBatcher_TimeTriggerFlushes(t *testing.T) {
	b := newEventBatcher(10_000, 50, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		return nil
	}, nil)
	defer b.Close()

	// Well below size threshold; only the ticker can release it.
	if err := b.Enqueue(context.Background(), mkEvents(1)); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

func TestEventBatcher_PublishErrorPropagates(t *testing.T) {
	want := errors.New("boom")
	b := newEventBatcher(2, maxFlushMillis, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		return want
	}, nil)
	defer b.Close()

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.Enqueue(context.Background(), mkEvents(1)); !errors.Is(err, want) {
				t.Errorf("expected boom, got %v", err)
			}
		}()
	}
	wg.Wait()
}

// Landed-but-failed attempts never duplicate.
func TestEventBatcher_RetryReusesDedupToken(t *testing.T) {
	errReset := errors.New("connection reset")
	tests := []struct {
		name      string
		attempt   func(n int) (lands bool, err error)
		wantErr   bool
		wantCalls int
	}{
		{"landed but reported failure is written once", func(n int) (bool, error) {
			if n == 1 {
				return true, errReset
			}
			return true, nil
		}, false, 2},
		{"failed before landing lands on retry", func(n int) (bool, error) {
			if n == 1 {
				return false, errReset
			}
			return true, nil
		}, false, 2},
		{"every attempt failing nacks", func(int) (bool, error) {
			return false, errReset
		}, true, writeAttempts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var tokens []string
			landedTokens := make(map[string]bool)
			written := make(map[string]int)

			b := newEventBatcher(2, maxFlushMillis, 0, func(_ context.Context, evts []*events.Event, token string) error {
				mu.Lock()
				defer mu.Unlock()
				tokens = append(tokens, token)
				lands, err := tt.attempt(len(tokens))
				if lands && !landedTokens[token] {
					landedTokens[token] = true
					for _, e := range evts {
						written[e.ID]++
					}
				}
				return err
			}, nil)
			defer b.Close()

			err := b.Enqueue(context.Background(), []*events.Event{{ID: "a"}, {ID: "b"}})

			mu.Lock()
			defer mu.Unlock()
			if tt.wantErr != (err != nil) {
				t.Fatalf("wantErr %v, got %v", tt.wantErr, err)
			}
			if len(tokens) != tt.wantCalls {
				t.Fatalf("want %d attempts, got %d", tt.wantCalls, len(tokens))
			}
			for _, token := range tokens {
				if token == "" || token != tokens[0] {
					t.Fatalf("attempts must share one token, got %v", tokens)
				}
			}
			if !tt.wantErr && (written["a"] != 1 || written["b"] != 1) {
				t.Fatalf("each event written once, got %v", written)
			}
		})
	}
}

func TestEventBatcher_CloseReleasesInFlight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	b := newEventBatcher(1, maxFlushMillis, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		close(started)
		<-release
		return nil
	}, nil)

	done := make(chan error, 1)
	go func() {
		done <- b.Enqueue(context.Background(), mkEvents(1))
	}()
	<-started

	closed := make(chan struct{})
	go func() {
		b.Close()
		close(closed)
	}()
	close(release)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Enqueue hung across Close")
	}
	<-closed

	// Enqueue after Close must not hang; it returns an error.
	if err := b.Enqueue(context.Background(), mkEvents(1)); !errors.Is(err, errBatcherClosed) {
		t.Fatalf("expected closed error, got %v", err)
	}
}

// Panic fails waiters; collector survives.
func TestEventBatcher_PublishPanicRecoversAndSurvives(t *testing.T) {
	var boom int32 = 1
	b := newEventBatcher(1, maxFlushMillis, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		if atomic.LoadInt32(&boom) == 1 {
			panic("kaboom")
		}
		return nil
	}, nil)
	defer b.Close()

	done := make(chan error, 1)
	go func() { done <- b.Enqueue(context.Background(), mkEvents(1)) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from panicking publish, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Enqueue hung on publish panic")
	}

	// Collector must still serve the next batch with a healthy publish.
	atomic.StoreInt32(&boom, 0)
	done2 := make(chan error, 1)
	go func() { done2 <- b.Enqueue(context.Background(), mkEvents(1)) }()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("expected nil after recovery, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("collector did not survive panic")
	}
}

// Cancelled ctx never reports success.
func TestEventBatcher_EnqueueRespectsCtxCancel(t *testing.T) {
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	b := newEventBatcher(1, maxFlushMillis, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-block
		return nil
	}, nil)
	defer func() { close(block); b.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Enqueue(ctx, mkEvents(1)) }()

	<-entered
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Enqueue ignored ctx cancellation")
	}
}

// Waiter released only after publish.
func TestEventBatcher_WaiterReleasedAfterPublish(t *testing.T) {
	var publishDone int32
	entered := make(chan struct{})
	release := make(chan struct{})
	b := newEventBatcher(1, maxFlushMillis, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		close(entered)
		<-release
		atomic.StoreInt32(&publishDone, 1)
		return nil
	}, nil)
	defer b.Close()

	done := make(chan error, 1)
	go func() { done <- b.Enqueue(context.Background(), mkEvents(1)) }()
	<-entered
	select {
	case <-done:
		close(release)
		t.Fatal("waiter released before publish completed")
	default:
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if atomic.LoadInt32(&publishDone) != 1 {
		t.Fatal("waiter released before publish completed")
	}
}

// Router drains first; batcher still flushes.
func TestEventBatcher_ShutdownSequenceNoDeadlock(t *testing.T) {
	published := make(chan struct{}, 1)
	b := newEventBatcher(100, 20, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		published <- struct{}{}
		return nil
	}, nil)

	handlerDone := make(chan error, 1)
	go func() { handlerDone <- b.Enqueue(context.Background(), mkEvents(1)) }()

	shutdown := make(chan error, 1)
	go func() {
		err := <-handlerDone
		b.Close()
		shutdown <- err
	}()

	select {
	case err := <-shutdown:
		if err != nil {
			t.Fatalf("in-flight handler got %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown sequence deadlocked")
	}

	select {
	case <-published:
	default:
		t.Fatal("in-flight item was dropped, not flushed")
	}
}

func TestEventBatcher_CloseFlushesBelowThreshold(t *testing.T) {
	var published, calls int32
	release, stalled := make(chan struct{}), make(chan struct{})
	b := newEventBatcher(100, maxFlushMillis, 0, func(ctx context.Context, evts []*events.Event, _ string) error {
		// Stall the collector so items stay queued.
		if atomic.AddInt32(&calls, 1) == 1 {
			close(stalled)
			<-release
		}
		atomic.AddInt32(&published, int32(len(evts)))
		return nil
	}, nil)

	const waiters = 5
	results := make(chan error, waiters+1)
	go func() { results <- b.Enqueue(context.Background(), mkEvents(100)) }()
	<-stalled

	for i := 0; i < waiters; i++ {
		go func() { results <- b.Enqueue(context.Background(), mkEvents(1)) }()
	}
	for len(b.input) < waiters {
		runtime.Gosched()
	}

	go b.Close()
	<-b.done
	close(release)

	for i := 0; i <= waiters; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("queued waiter got %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiter hung across Close")
		}
	}
	if got := atomic.LoadInt32(&published); got != 100+waiters {
		t.Fatalf("published %d events, want %d", got, 100+waiters)
	}
}

func TestEventBatcher_FlushMillisBounds(t *testing.T) {
	tests := []struct {
		name   string
		millis int
		want   int
	}{
		{"unset uses default", 0, 50},
		{"overflowing uses default", 9_223_372_036_855, 50},
		{"above cap uses default", maxFlushMillis + 1, 50},
		{"cap kept", maxFlushMillis, maxFlushMillis},
		{"in range kept", 200, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newEventBatcher(1, tt.millis, 0, func(context.Context, []*events.Event, string) error { return nil }, nil)
			defer b.Close()
			if b.flushMillis != tt.want {
				t.Fatalf("flushMillis = %d, want %d", b.flushMillis, tt.want)
			}
		})
	}
}
