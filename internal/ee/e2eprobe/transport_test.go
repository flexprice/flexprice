package e2eprobe

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// lagging answers a resource with 404 for the first `stale` reads after it
// was created, the way a replica trailing the writer does.
type lagging struct {
	mu      sync.Mutex
	stale   int
	reads   int
	bodies  []string
	created bool
}

func (l *lagging) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/subscriptions":
		l.created = true
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"subs_1"}`))
	case strings.HasSuffix(r.URL.Path, "/search"):
		_, _ = w.Write([]byte(`{"items":[]}`))
	case r.URL.Path == "/subscriptions/subs_1" || r.URL.Path == "/invoices/preview":
		l.reads++
		l.bodies = append(l.bodies, string(body))
		if !l.created || l.reads <= l.stale {
			http.Error(w, `{"message":"subscription not found","http_status_code":404}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"subs_1"}`))
	default:
		http.NotFound(w, r)
	}
}

type fakeTime struct {
	mu      sync.Mutex
	now     time.Time
	slept   []time.Duration
	onSleep func()
}

func (f *fakeTime) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeTime) Sleep(d time.Duration) {
	f.mu.Lock()
	f.slept = append(f.slept, d)
	f.now = f.now.Add(d)
	if len(f.slept) > 10 {
		panic("retries did not stop")
	}
	hook := f.onSleep
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func newLagClient(t *testing.T, srv *httptest.Server, ft *fakeTime) (*http.Client, *ReadAfterWrite) {
	t.Helper()
	rt := NewReadAfterWrite(http.DefaultTransport, 3*time.Second)
	rt.now, rt.sleep = ft.Now, ft.Sleep
	return &http.Client{Transport: rt}, rt
}

func do(t *testing.T, c *http.Client, method, url, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func TestReadAfterWrite_RetriesANotFoundRightAfterAWrite(t *testing.T) {
	backend := &lagging{stale: 2}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	ft := &fakeTime{now: time.Date(2026, 12, 8, 3, 26, 43, 0, time.UTC)}
	c, rt := newLagClient(t, srv, ft)
	if resp := do(t, c, http.MethodPost, srv.URL+"/subscriptions", `{"plan":"p"}`); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", resp.StatusCode)
	}
	if resp := do(t, c, http.MethodGet, srv.URL+"/subscriptions/subs_1", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("a read a moment after the probe's own write is retried until the replica catches up, got %d", resp.StatusCode)
	}
	if backend.reads != 3 || len(ft.slept) != 2 {
		t.Fatalf("two stale answers, two waits, one hit: reads %d, waits %v", backend.reads, ft.slept)
	}
	if got := rt.Facts(); got["reads retried after a write"] != "1" {
		t.Fatalf("facts = %v", got)
	}
}

func TestReadAfterWrite_ReplaysThePostBody(t *testing.T) {
	backend := &lagging{stale: 1}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	c, _ := newLagClient(t, srv, &fakeTime{now: time.Now()})
	do(t, c, http.MethodPost, srv.URL+"/subscriptions", `{"plan":"p"}`)
	body := `{"subscription_id":"subs_1","period_start":"2026-12-08T00:00:00Z"}`
	if resp := do(t, c, http.MethodPost, srv.URL+"/invoices/preview", body); resp.StatusCode != http.StatusOK {
		t.Fatalf("preview = %d", resp.StatusCode)
	}
	if len(backend.bodies) != 2 || backend.bodies[0] != body || backend.bodies[1] != body {
		t.Fatalf("the retried request carries the same body: %q", backend.bodies)
	}
}

func TestReadAfterWrite_LeavesAColdNotFoundAlone(t *testing.T) {
	backend := &lagging{stale: 5}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	ft := &fakeTime{now: time.Now()}
	c, rt := newLagClient(t, srv, ft)
	if resp := do(t, c, http.MethodGet, srv.URL+"/subscriptions/subs_1", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("got %d", resp.StatusCode)
	}
	if backend.reads != 1 || len(ft.slept) != 0 {
		t.Fatalf("a 404 with no write of ours before it is the answer: reads %d, waits %v", backend.reads, ft.slept)
	}
	do(t, c, http.MethodPost, srv.URL+"/subscriptions", `{}`)
	ft.Sleep(4 * time.Second)
	ft.slept = nil
	if resp := do(t, c, http.MethodGet, srv.URL+"/subscriptions/subs_1", ""); resp.StatusCode != http.StatusNotFound || len(ft.slept) != 0 {
		t.Fatalf("past the grace a 404 stands: %d, waits %v", resp.StatusCode, ft.slept)
	}
	if got := rt.Facts(); len(got) != 0 {
		t.Fatalf("nothing was retried, so there is nothing to report: %v", got)
	}
}

func TestReadAfterWrite_GivesUpWhenTheGraceEnds(t *testing.T) {
	backend := &lagging{stale: 1000}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	ft := &fakeTime{now: time.Now()}
	c, rt := newLagClient(t, srv, ft)
	do(t, c, http.MethodPost, srv.URL+"/subscriptions", `{}`)
	resp := do(t, c, http.MethodGet, srv.URL+"/subscriptions/subs_1", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("got %d", resp.StatusCode)
	}
	var total time.Duration
	for _, d := range ft.slept {
		total += d
	}
	if total != 3*time.Second || backend.reads < 4 {
		t.Fatalf("retries stop exactly at the grace: waited %s over %d reads (%v)", total, backend.reads, ft.slept)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(`{}`), &body)
	if got := rt.Facts(); got["reads retried after a write"] != "1" || got["reads still missing after 3s"] != "1" {
		t.Fatalf("facts = %v", got)
	}
}

func TestReadAfterWrite_ASearchIsNotAWrite(t *testing.T) {
	backend := &lagging{stale: 5}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	ft := &fakeTime{now: time.Now()}
	c, _ := newLagClient(t, srv, ft)
	if resp := do(t, c, http.MethodPost, srv.URL+"/subscriptions/search", `{"limit":10}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("search = %d", resp.StatusCode)
	}
	if resp := do(t, c, http.MethodGet, srv.URL+"/subscriptions/subs_1", ""); resp.StatusCode != http.StatusNotFound || len(ft.slept) != 0 {
		t.Fatalf("a POST that only reads opens no grace: %d, waits %v", resp.StatusCode, ft.slept)
	}
}

func TestReadAfterWrite_TheGraceIsFixedByTheWriteThatOpenedIt(t *testing.T) {
	backend := &lagging{stale: 1000}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	ft := &fakeTime{now: time.Now()}
	c, rt := newLagClient(t, srv, ft)
	do(t, c, http.MethodPost, srv.URL+"/subscriptions", `{}`)
	// Another binding keeps writing while this read waits.
	ft.onSleep = rt.markWrite
	if resp := do(t, c, http.MethodGet, srv.URL+"/subscriptions/subs_1", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("got %d", resp.StatusCode)
	}
	var total time.Duration
	for _, d := range ft.slept {
		total += d
	}
	if total != 3*time.Second {
		t.Fatalf("writes by other bindings must not extend the grace of this read: waited %s (%v)", total, ft.slept)
	}
}

func TestNewSDKClient_ToleratesAReplicaTrailingItsOwnWrite(t *testing.T) {
	backend := &lagging{stale: 1}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	lag := NewReadAfterWrite(http.DefaultTransport, 3*time.Second)
	ft := &fakeTime{now: time.Now()}
	lag.now, lag.sleep = ft.Now, ft.Sleep
	client := NewSDKClient(srv.URL, "key", WithTransport(lag))
	var created map[string]any
	if err := client.Raw().Do(context.Background(), http.MethodPost, "/subscriptions", map[string]any{"plan": "p"}, &created); err != nil {
		t.Fatal(err)
	}
	var sub map[string]any
	if err := client.Raw().Do(context.Background(), http.MethodGet, "/subscriptions/subs_1", nil, &sub); err != nil {
		t.Fatalf("the SDK client reads through the transport: %v", err)
	}
	if backend.reads != 2 || sub["id"] != "subs_1" {
		t.Fatalf("reads %d, sub %v", backend.reads, sub)
	}
}
