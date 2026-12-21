package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

// Returned by Enqueue after Close.
var errBatcherClosed = errors.New("event batcher is closed")

// Under handler deadline and deletion wait.
const maxFlushMillis = 10 * 1000

// Bounds one flush; stalls cannot hang shutdown.
const defaultWriteTimeout = 30 * time.Second

// Attempts per flush, all within writeTimeout.
const writeAttempts = 3

// Pause between attempts of one flush.
const writeRetryBackoff = 100 * time.Millisecond

// One message's events plus its result barrier.
type batchItem struct {
	events []*events.Event
	result chan error
}

// Coalesces Enqueue callers into one write.
type eventBatcher struct {
	input        chan batchItem
	write        func(ctx context.Context, evts []*events.Event, dedupToken string) error
	flushSize    int
	flushMillis  int
	writeTimeout time.Duration
	logger       *logger.Logger

	closeOnce sync.Once
	done      chan struct{}
	stopped   chan struct{}
	wg        sync.WaitGroup
}

func newEventBatcher(
	flushSize, flushMillis int,
	writeTimeout time.Duration,
	write func(ctx context.Context, evts []*events.Event, dedupToken string) error,
	log *logger.Logger,
) *eventBatcher {
	if flushSize <= 0 {
		flushSize = 500
	}
	if flushMillis <= 0 || flushMillis > maxFlushMillis {
		flushMillis = 50
	}
	if writeTimeout <= 0 {
		writeTimeout = defaultWriteTimeout
	}
	b := &eventBatcher{
		input:        make(chan batchItem, 256),
		write:        write,
		flushSize:    flushSize,
		flushMillis:  flushMillis,
		writeTimeout: writeTimeout,
		logger:       log,
		done:         make(chan struct{}),
		stopped:      make(chan struct{}),
	}
	b.wg.Add(1)
	go b.run()
	return b
}

// Enqueue blocks until the write returns its result.
func (b *eventBatcher) Enqueue(ctx context.Context, evts []*events.Event) error {
	if len(evts) == 0 {
		return nil
	}
	item := batchItem{events: evts, result: make(chan error, 1)}
	select {
	case b.input <- item:
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		return errBatcherClosed
	}
	select {
	case err := <-item.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		// Drained items still get their result.
		select {
		case err := <-item.result:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-b.stopped:
			select {
			case err := <-item.result:
				return err
			default:
				return errBatcherClosed
			}
		}
	}
}

func (b *eventBatcher) run() {
	defer b.wg.Done()
	defer close(b.stopped)

	ticker := time.NewTicker(time.Duration(b.flushMillis) * time.Millisecond)
	defer ticker.Stop()

	var pending []batchItem
	pendingCount := 0

	flush := func() {
		if len(pending) == 0 {
			return
		}
		all := make([]*events.Event, 0, pendingCount)
		for _, it := range pending {
			all = append(all, it.events...)
		}
		err := b.writeWithRetry(all)
		for _, it := range pending {
			it.result <- err
		}
		pending = pending[:0]
		pendingCount = 0
	}

	for {
		select {
		case item := <-b.input:
			pending = append(pending, item)
			pendingCount += len(item.events)
			if pendingCount >= b.flushSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-b.done:
			// Publish accepted items rather than failing them.
			for {
				select {
				case item := <-b.input:
					pending = append(pending, item)
					pendingCount += len(item.events)
				default:
					flush()
					return
				}
			}
		}
	}
}

// One token lets ClickHouse drop resends.
func (b *eventBatcher) writeWithRetry(all []*events.Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), b.writeTimeout)
	defer cancel()

	dedupToken := types.GenerateUUID()
	attemptTimeout := b.writeTimeout / writeAttempts

	var err error
	for attempt := 1; attempt <= writeAttempts; attempt++ {
		err = b.writeRecovered(ctx, attemptTimeout, all, dedupToken)
		if err == nil {
			return nil
		}
		if attempt == writeAttempts {
			break
		}

		select {
		case <-ctx.Done():
			return err
		case <-time.After(writeRetryBackoff):
		}
	}
	return err
}

// Turns a write panic into an error.
func (b *eventBatcher) writeRecovered(ctx context.Context, timeout time.Duration, all []*events.Event, dedupToken string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("write panicked: %v", r)
			if b.logger != nil {
				b.logger.Error(ctx, "event batcher write panicked", "error", err)
			}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return b.write(ctx, all, dedupToken)
}

// Close flushes pending items and stops.
func (b *eventBatcher) Close() {
	b.closeOnce.Do(func() {
		close(b.done)
	})
	b.wg.Wait()
}
