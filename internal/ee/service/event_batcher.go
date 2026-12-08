package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
)

// Returned by Enqueue after Close.
var errBatcherClosed = errors.New("event batcher is closed")

// Bounds one flush; stalls cannot hang shutdown.
const defaultPublishTimeout = 30 * time.Second

// One message's events plus its result barrier.
type batchItem struct {
	events []*events.Event
	result chan error
}

// Coalesces Enqueue callers into one publish.
type eventBatcher struct {
	input          chan batchItem
	publish        func(ctx context.Context, evts []*events.Event) error
	flushSize      int
	flushMillis    int
	publishTimeout time.Duration
	logger         *logger.Logger

	closeOnce sync.Once
	done      chan struct{}
	wg        sync.WaitGroup
}

func newEventBatcher(
	flushSize, flushMillis int,
	publishTimeout time.Duration,
	publish func(ctx context.Context, evts []*events.Event) error,
	log *logger.Logger,
) *eventBatcher {
	if flushSize <= 0 {
		flushSize = 500
	}
	if flushMillis <= 0 {
		flushMillis = 50
	}
	if publishTimeout <= 0 {
		publishTimeout = defaultPublishTimeout
	}
	b := &eventBatcher{
		input:          make(chan batchItem, 256),
		publish:        publish,
		flushSize:      flushSize,
		flushMillis:    flushMillis,
		publishTimeout: publishTimeout,
		logger:         log,
		done:           make(chan struct{}),
	}
	b.wg.Add(1)
	go b.run()
	return b
}

// Enqueue blocks until publish returns its result.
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
		b.wg.Wait()
		select {
		case err := <-item.result:
			return err
		default:
			return errBatcherClosed
		}
	}
}

func (b *eventBatcher) run() {
	defer b.wg.Done()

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
		err := b.publishRecovered(all)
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

// Turns a publish panic into an error.
func (b *eventBatcher) publishRecovered(all []*events.Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("publish panicked: %v", r)
			if b.logger != nil {
				b.logger.Error(context.Background(), "event batcher publish panicked", "error", err)
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), b.publishTimeout)
	defer cancel()
	return b.publish(ctx, all)
}

// Close flushes pending items and stops.
func (b *eventBatcher) Close() {
	b.closeOnce.Do(func() {
		close(b.done)
	})
	b.wg.Wait()
}
