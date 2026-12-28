package e2eprobe

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// SlowCalls collects the API calls of one run that took longer than its limit.
type SlowCalls struct {
	limit time.Duration

	mu    sync.Mutex
	lines []string
}

type slowCallsKey struct{}

// WithSlowCalls returns a context whose API calls are timed against limit and
// the collector they report to.
func WithSlowCalls(ctx context.Context, limit time.Duration) (context.Context, *SlowCalls) {
	s := &SlowCalls{limit: limit}
	return context.WithValue(ctx, slowCallsKey{}, s), s
}

func (s *SlowCalls) note(req *http.Request, took time.Duration) {
	if took <= s.limit {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, fmt.Sprintf("%s %s took %s (limit %s)", req.Method, req.URL.Path, took.Round(100*time.Millisecond), s.limit))
}

// Judge fails a run that passed on slow answers: the values were right, but a
// customer waited for them. A run that already failed or skipped keeps its result.
func (s *SlowCalls) Judge(r Result) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Status != StatusPass || len(s.lines) == 0 {
		return r
	}
	slow := Mismatch("slow_call", s.lines, r.Attrs)
	slow.Infra = true
	return slow
}

// CallTimer times every call for the run on the request's context. It sits
// under ReadAfterWrite, so the wait between retries never counts as the API's time.
type CallTimer struct {
	next http.RoundTripper
	now  func() time.Time
}

func NewCallTimer(next http.RoundTripper) *CallTimer {
	if next == nil {
		next = http.DefaultTransport
	}
	return &CallTimer{next: next, now: time.Now}
}

func (t *CallTimer) RoundTrip(req *http.Request) (*http.Response, error) {
	start := t.now()
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if s, ok := req.Context().Value(slowCallsKey{}).(*SlowCalls); ok {
		resp.Body = &timedBody{ReadCloser: resp.Body, done: sync.OnceFunc(func() { s.note(req, t.now().Sub(start)) })}
	}
	return resp, nil
}

// timedBody ends a call when its answer has been read: the transport returns
// as soon as the headers are in.
type timedBody struct {
	io.ReadCloser
	done func()
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.done()
	}
	return n, err
}

func (b *timedBody) Close() error {
	b.done()
	return b.ReadCloser.Close()
}
