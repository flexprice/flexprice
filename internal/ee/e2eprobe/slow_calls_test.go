package e2eprobe

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdkerrors "github.com/flexprice/go-sdk/v2/models/errors"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSlowCalls_JudgesOnlyARunThatPassed(t *testing.T) {
	infra := Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	cases := []struct {
		name      string
		took      time.Duration
		run       Result
		wantStep  string
		wantInfra bool
	}{
		{"an answer at the limit passes", 5 * time.Second, Pass(), "", false},
		{"a slow answer fails a passing run", 7800 * time.Millisecond, Pass(), "slow_call", true},
		{"a wrong value outranks a slow answer", 7800 * time.Millisecond, Mismatch("assert", []string{"sum: want 1, got 2"}, nil), "assert", false},
		{"an API error keeps its own step", 7800 * time.Millisecond, infra, "get", true},
		{"a skip stays a skip", 7800 * time.Millisecond, Skip("window", "partial hour"), "window", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ft := &fakeTime{now: time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)}
			timer := NewCallTimer(roundTripFunc(func(*http.Request) (*http.Response, error) {
				ft.Sleep(tc.took)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}))
			timer.now = ft.Now
			ctx, slow := WithSlowCalls(context.Background(), 5*time.Second)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.test/v1/wallets/wal_1/balance/real-time?x=1", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := timer.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()

			got := slow.Judge(tc.run)
			if got.Step != tc.wantStep || got.Infra != tc.wantInfra {
				t.Fatalf("result = %+v", got)
			}
			if tc.wantStep == "slow_call" && got.Reason != "GET /v1/wallets/wal_1/balance/real-time took 7.8s (limit 5s)" {
				t.Errorf("reason = %q", got.Reason)
			}
		})
	}
}

// slowBody answers its headers at once and its content after the wait.
type slowBody struct {
	io.Reader
	wait func()
}

func (b *slowBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.wait()
	}
	return n, err
}
func (*slowBody) Close() error { return nil }

func TestCallTimer_CountsTheTimeTheAnswerTakesToArrive(t *testing.T) {
	ft := &fakeTime{now: time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)}
	timer := NewCallTimer(roundTripFunc(func(*http.Request) (*http.Response, error) {
		body := &slowBody{Reader: strings.NewReader("{}"), wait: func() { ft.Sleep(6 * time.Second) }}
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	}))
	timer.now = ft.Now
	ctx, slow := WithSlowCalls(context.Background(), 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.test/v1/wallets/wal_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := timer.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	ft.Sleep(time.Minute) // what the caller does with the answer is not the API's time
	_ = resp.Body.Close()
	if got := slow.Judge(Pass()); got.Reason != "GET /v1/wallets/wal_1 took 6s (limit 5s)" || len(got.Mismatches) != 1 {
		t.Fatalf("result = %+v", got)
	}
}

func TestCallTimer_LeavesOutTheWaitForATrailingReplica(t *testing.T) {
	srv := httptest.NewServer(&lagging{stale: 2})
	defer srv.Close()
	ft := &fakeTime{now: time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)}
	timer := NewCallTimer(nil)
	timer.now = ft.Now
	guard := NewReadAfterWrite(timer, 3*time.Second)
	guard.now, guard.sleep = ft.Now, ft.Sleep
	client := &http.Client{Transport: guard}
	do(t, client, http.MethodPost, srv.URL+"/subscriptions", `{}`)

	ctx, slow := WithSlowCalls(context.Background(), 100*time.Millisecond)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/subscriptions/subs_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(ft.slept) == 0 {
		t.Fatal("setup: the read must have been retried")
	}
	if got := slow.Judge(Pass()); got.Status != StatusPass {
		t.Fatalf("the retries' own wait is not the API's time: %+v", got)
	}
}
