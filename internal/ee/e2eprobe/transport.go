package e2eprobe

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// ReadAfterWrite retries a 404 answered within the grace after one of the
// probe's own writes. The API serves reads from a replica that may trail the
// writer by a moment, and a monitor that fails on that moment measures the
// replica, not the product; past the grace the 404 stands and is counted.
type ReadAfterWrite struct {
	next  http.RoundTripper
	grace time.Duration
	now   func() time.Time
	sleep func(time.Duration)

	mu        sync.Mutex
	lastWrite time.Time
	retried   int
	missing   int
}

func NewReadAfterWrite(next http.RoundTripper, grace time.Duration) *ReadAfterWrite {
	if next == nil {
		next = http.DefaultTransport
	}
	return &ReadAfterWrite{next: next, grace: grace, now: time.Now, sleep: time.Sleep}
}

const (
	retryStep     = 150 * time.Millisecond
	maxReplayBody = 4 << 20
)

func (t *ReadAfterWrite) RoundTrip(req *http.Request) (*http.Response, error) {
	replay, err := replayable(req)
	if err != nil {
		return nil, err
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if isWrite(req.Method) && resp.StatusCode < 300 {
		t.markWrite()
		return resp, nil
	}
	if resp.StatusCode != http.StatusNotFound || replay == nil {
		return resp, nil
	}
	since, written := t.sinceWrite()
	if !written || since >= t.grace {
		return resp, nil
	}
	delay := retryStep
	for since < t.grace {
		drain(resp)
		t.sleep(min(delay, t.grace-since))
		delay *= 2
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		if err := replay(); err != nil {
			return nil, err
		}
		if resp, err = t.next.RoundTrip(req); err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusNotFound {
			break
		}
		since, _ = t.sinceWrite()
	}
	t.count(resp.StatusCode == http.StatusNotFound)
	return resp, nil
}

// Facts reports what the guard did, for the digest; nothing retried is nothing to say.
func (t *ReadAfterWrite) Facts() map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	facts := map[string]string{}
	if t.retried == 0 {
		return facts
	}
	facts["reads retried after a write"] = strconv.Itoa(t.retried)
	if t.missing > 0 {
		facts[fmt.Sprintf("reads still missing after %s", t.grace)] = strconv.Itoa(t.missing)
	}
	return facts
}

func (t *ReadAfterWrite) markWrite() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastWrite = t.now()
}

func (t *ReadAfterWrite) sinceWrite() (time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastWrite.IsZero() {
		return 0, false
	}
	return t.now().Sub(t.lastWrite), true
}

func (t *ReadAfterWrite) count(stillMissing bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retried++
	if stillMissing {
		t.missing++
	}
}

func isWrite(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// replayable makes the request body re-sendable and returns what resets it
// before a retry; nil means the body is too large to keep.
func replayable(req *http.Request) (func() error, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return func() error { return nil }, nil
	}
	if req.GetBody == nil {
		if req.ContentLength > maxReplayBody {
			return nil, nil
		}
		buf, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(buf))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf)), nil }
	}
	return func() error {
		body, err := req.GetBody()
		if err != nil {
			return err
		}
		req.Body = body
		return nil
	}, nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}
