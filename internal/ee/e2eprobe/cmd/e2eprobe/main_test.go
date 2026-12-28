package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/bootstrap"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/logger"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
)

type stubStore struct {
	apiKey   string
	secretID string
	readErr  error
	writeErr error
	wrote    bool
}

func (s *stubStore) Read(_ context.Context, _, _, _ string) (string, string, error) {
	return s.apiKey, s.secretID, s.readErr
}

func (s *stubStore) Write(_ context.Context, _, _, _ string, _ *bootstrap.Credentials) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	s.wrote = true
	return nil
}

func TestResolveAPIKey_PrefersStoredKeyOverMinting(t *testing.T) {
	store := &stubStore{apiKey: "sk_stored"}
	cfg := &e2eprobe.Config{
		Email:               "a@b.c",
		Password:            "pw12345678",
		BootstrapSecretName: "probe-bootstrap",
		BootstrapSecretKey:  "api-key",
		PodNamespace:        "flexprice",
	}

	key, err := resolveAPIKey(context.Background(), cfg, store, func() (*bootstrap.Credentials, error) {
		t.Fatal("must not mint when the Secret already holds a key")
		return nil, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key != "sk_stored" {
		t.Errorf("key = %q, want sk_stored", key)
	}
}

func TestResolveAPIKey_MintsAndWritesWhenSecretEmpty(t *testing.T) {
	store := &stubStore{apiKey: ""}
	cfg := &e2eprobe.Config{
		Email:               "a@b.c",
		Password:            "pw12345678",
		BootstrapSecretName: "probe-bootstrap",
		BootstrapSecretKey:  "api-key",
		PodNamespace:        "flexprice",
	}

	key, err := resolveAPIKey(context.Background(), cfg, store, func() (*bootstrap.Credentials, error) {
		return bootstrap.NewCredentialsForTest("sk_new", "tenant_1", "env_1", "secret_1"), nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key != "sk_new" {
		t.Errorf("key = %q, want sk_new", key)
	}
	if !store.wrote {
		t.Error("expected the minted key to be persisted")
	}
}

func TestResolveAPIKey_WriteFailureIsFatalInCluster(t *testing.T) {
	store := &stubStore{apiKey: "", writeErr: errors.New("forbidden")}
	cfg := &e2eprobe.Config{
		Email: "a@b.c", Password: "pw12345678",
		BootstrapSecretName: "probe-bootstrap", BootstrapSecretKey: "api-key",
		PodNamespace: "flexprice",
	}

	_, err := resolveAPIKey(context.Background(), cfg, store, func() (*bootstrap.Credentials, error) {
		return bootstrap.NewCredentialsForTest("sk_new", "t", "e", "s"), nil
	})
	if err == nil {
		t.Fatal("a failed write in-cluster must be fatal, or the probe re-mints forever")
	}
}

func TestResolveAPIKey_OutsideClusterSkipsPersistence(t *testing.T) {
	cfg := &e2eprobe.Config{Email: "a@b.c", Password: "pw12345678"}

	key, err := resolveAPIKey(context.Background(), cfg, nil, func() (*bootstrap.Credentials, error) {
		return bootstrap.NewCredentialsForTest("sk_local", "t", "e", "s"), nil
	})
	if err != nil {
		t.Fatalf("running outside a cluster must still work: %v", err)
	}
	if key != "sk_local" {
		t.Errorf("key = %q, want sk_local", key)
	}
}

func TestValidateCommand_RejectsUnknownScenario(t *testing.T) {
	var out bytes.Buffer
	err := validateSuite("", scenario.NewCatalog(), &out)
	if err == nil || !strings.Contains(err.Error(), "provision") {
		t.Fatalf("an empty catalog must reject the default suite's scenarios, got %v", err)
	}
}

func TestDescribeCommand_PrintsMatrix(t *testing.T) {
	cat := newCatalog()
	var out bytes.Buffer
	if err := describeSuite("", cat, &out, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "events/day: 65760") || !strings.Contains(out.String(), "taxed") {
		t.Errorf("describe output:\n%s", out.String())
	}
	if err := validateSuite("", cat, &out); err != nil {
		t.Errorf("validate with a complete catalog: %v", err)
	}
}

func TestValidateCommand_DefaultSuiteWithRealCatalog(t *testing.T) {
	var out bytes.Buffer
	if err := validateSuite("", newCatalog(), &out); err != nil {
		t.Fatalf("the embedded suite must validate against the shipped catalog: %v", err)
	}
	if !strings.Contains(out.String(), "52 bindings") || !strings.Contains(out.String(), "65760 events/day") {
		t.Errorf("summary = %q", out.String())
	}
}

func TestFilterBindings_KeepsOnlyNamedScenarios(t *testing.T) {
	bs := []suite.Binding{{Scenario: "usage", Persona: "a"}, {Scenario: "ingest", Persona: "a"}, {Scenario: "preflight"}}
	got := filterBindings(bs, splitList(" usage, preflight ,"))
	if len(got) != 2 || got[0].Scenario != "usage" || got[1].Scenario != "preflight" {
		t.Fatalf("filtered = %+v", got)
	}
	if got := splitList(""); got != nil {
		t.Errorf("an empty list must stay nil, got %v", got)
	}
}

func TestResolveBinding_NeedsAPersonaOnlyWhenAmbiguous(t *testing.T) {
	bs := []suite.Binding{{Scenario: "usage", Persona: "a"}, {Scenario: "usage", Persona: "b"}, {Scenario: "preflight"}}
	if _, err := resolveBinding(bs, "usage", ""); err == nil || !strings.Contains(err.Error(), "--persona") {
		t.Fatalf("two personas need a choice, got %v", err)
	}
	if b, err := resolveBinding(bs, "usage", "b"); err != nil || b.Persona != "b" {
		t.Fatalf("binding = %+v, err = %v", b, err)
	}
	if b, err := resolveBinding(bs, "preflight", ""); err != nil || b.Scenario != "preflight" {
		t.Fatalf("a tenant-level scenario needs no persona: %+v, %v", b, err)
	}
	if _, err := resolveBinding(bs, "nope", ""); err == nil || !strings.Contains(err.Error(), "describe") {
		t.Fatalf("an unknown scenario points at describe, got %v", err)
	}
}

func TestRunOnce_RunsOneBindingAgainstTheFake(t *testing.T) {
	cat := newCatalog()
	fc := probetest.New()
	// The fake's subscriptions start an hour ago, so the first tick is theirs to own.
	fc.Clock = func() time.Time { return time.Now().Add(-time.Hour) }
	rt, err := newRuntime(cat, &e2eprobe.Config{}, suite.Default(), fc, logger.Noop(), "run-test", runtimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runOnce(context.Background(), rt, "ingest", "taxed", false, &out, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "ingest · taxed: PASS") || len(fc.Event.Batches) != 1 {
		t.Fatalf("output = %q, batches = %d", out.String(), len(fc.Event.Batches))
	}
	var js bytes.Buffer
	_ = runOnce(context.Background(), rt, "preflight", "", true, &js, &bytes.Buffer{})
	if !strings.Contains(js.String(), `"status"`) {
		t.Fatalf("json output = %q", js.String())
	}
	if _, err := newRuntime(cat, &e2eprobe.Config{}, suite.Default(), fc, logger.Noop(), "run-test", runtimeOptions{only: []string{"nope"}}); err == nil {
		t.Fatal("--only naming nothing in the suite is an error")
	}
	if _, err := resolveBinding(rt.bindings, "usage", ""); err == nil {
		t.Fatal("usage binds to several personas in the default suite")
	}
}

func TestValidateCommand_ExampleSuite(t *testing.T) {
	var out bytes.Buffer
	if err := validateSuite("suite.example.yaml", newCatalog(), &out); err != nil {
		t.Fatalf("the shipped example must validate against the shipped catalog: %v", err)
	}
}

func TestDescribeCommand_RendersBeforeReportingValidationErrors(t *testing.T) {
	path := t.TempDir() + "/suite.yaml"
	if err := os.WriteFile(path, []byte("version: 1\ndefaults:\n  load:\n    max_events_per_day: 1000\npersonas:\n  - name: solo\n    traits: [subscription]\n    events: standard\nscenarios:\n  - { name: ingest }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	err := describeSuite(path, newCatalog(), &out, &errOut)
	if err == nil || !strings.Contains(errOut.String(), "exceeds") {
		t.Fatalf("an over-budget suite must still be reported: err=%v stderr=%q", err, errOut.String())
	}
	if !strings.Contains(out.String(), "solo") || !strings.Contains(out.String(), "events/day") {
		t.Fatalf("describe must render the suite before judging it:\n%s", out.String())
	}
}

// fakeBootstrapAPI stands in for signup, environments and key minting; every
// other path is answered by other.
func fakeBootstrapAPI(t *testing.T, other http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	// Tests must not see a real cluster or a stray dry-run flag from the shell.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("E2EPROBE_DRY_RUN", "")
	var mints atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/signup", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"jwt-abc","user_id":"user_1","tenant_id":"tenant_1"}`))
	})
	mux.HandleFunc("GET /environments", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer jwt-abc" {
			http.Error(w, "missing bearer", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"environments":[{"id":"env_1","name":"Sandbox"}],"total":1}`))
	})
	mux.HandleFunc("POST /secrets/api/keys", func(w http.ResponseWriter, _ *http.Request) {
		mints.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"secret":{"id":"secret_1"},"api_key":"sk_minted"}`))
	})
	mux.HandleFunc("/", other)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &mints
}

// TestBootstrapIfNeeded_HandsTheKeyToTheOperatorNotTheLog: outside a cluster
// the minted key goes to the writer the caller chose, never through the log,
// which the support bundle replays.
func TestBootstrapIfNeeded_HandsTheKeyToTheOperatorNotTheLog(t *testing.T) {
	srv, mints := fakeBootstrapAPI(t, http.NotFound)
	keyFile := filepath.Join(t.TempDir(), "e2eprobe-bootstrap.json")
	cfg := &e2eprobe.Config{APIHost: srv.URL, Email: "probe@example.test", Password: "password12345", BootstrapFile: keyFile}
	lg, err := logger.New("info")
	if err != nil {
		t.Fatal(err)
	}
	var keyOut bytes.Buffer
	if err := bootstrapIfNeeded(context.Background(), cfg, lg, "run-test", &keyOut); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if cfg.APIKey != "sk_minted" || !strings.Contains(keyOut.String(), "sk_minted") {
		t.Fatalf("key = %q, operator output = %q", cfg.APIKey, keyOut.String())
	}
	for _, line := range lg.Recent() {
		if strings.Contains(line, "sk_minted") {
			t.Fatalf("the minted key must not be logged: %s", line)
		}
	}
	// A second start outside a cluster reads the key back from the bootstrap file instead of minting again.
	again := &e2eprobe.Config{APIHost: srv.URL, Email: "probe@example.test", Password: "password12345", BootstrapFile: keyFile}
	if err := bootstrapIfNeeded(context.Background(), again, lg, "run-test-2", &keyOut); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if again.APIKey != "sk_minted" || mints.Load() != 1 {
		t.Fatalf("the stored key must win: key=%q mints=%d", again.APIKey, mints.Load())
	}
}

// TestOnceCommand_BootstrapsWhenOnlyCredentialsAreSet answers everything after
// the mint with 503 while recording the key the probe presents.
func TestOnceCommand_BootstrapsWhenOnlyCredentialsAreSet(t *testing.T) {
	seen := make(chan string, 1)
	srv, _ := fakeBootstrapAPI(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.Header.Get("x-api-key"):
		default:
		}
		http.Error(w, "down", http.StatusServiceUnavailable)
	})
	t.Setenv("E2EPROBE_API_HOST", srv.URL)
	t.Setenv("E2EPROBE_API_KEY", "")
	t.Setenv("E2EPROBE_EMAIL", "probe@example.test")
	t.Setenv("E2EPROBE_PASSWORD", "password12345")
	t.Setenv("E2EPROBE_BOOTSTRAP_FILE", filepath.Join(t.TempDir(), "e2eprobe-bootstrap.json"))
	err := once(newCatalog(), "", "preflight", "", false, &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil && (strings.Contains(err.Error(), "bootstrap") || strings.Contains(err.Error(), "E2EPROBE_API_KEY")) {
		t.Fatalf("once must sign up and mint a key when only credentials are configured, got %v", err)
	}
	select {
	case key := <-seen:
		if key != "sk_minted" {
			t.Fatalf("the probe must call the API with the key it minted, got %q", key)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no probe call reached the API after bootstrap")
	}
}

func TestRunOnce_ProvisioningNoteStaysOffStdout(t *testing.T) {
	fc := probetest.New()
	fc.Customer.CreateErr = probetest.ServerError(503)
	rt, err := newRuntime(newCatalog(), &e2eprobe.Config{}, suite.Default(), fc, logger.Noop(), "run-test", runtimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	_ = runOnce(context.Background(), rt, "preflight", "", true, &out, &errOut)
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("stdout must be one JSON document: %v\n%s", err, out.String())
	}
	if !strings.Contains(errOut.String(), "provisioning incomplete") {
		t.Fatalf("the provisioning note belongs on stderr, got %q", errOut.String())
	}
}

func TestParseCommandLine_RejectsFlagsOfOtherCommands(t *testing.T) {
	if _, _, err := parseCommandLine(io.Discard, []string{"once", "--only", "usage"}); err == nil {
		t.Fatal("once must not accept run's --only")
	}
	if _, _, err := parseCommandLine(io.Discard, []string{"run", "--scenario", "usage"}); err == nil {
		t.Fatal("run must not accept once's --scenario")
	}
	cmd, opts, err := parseCommandLine(io.Discard, []string{"--suite", "x.yaml"})
	if err != nil || cmd != "run" || opts.suitePath != "x.yaml" {
		t.Fatalf("flags without a command mean run: %q %+v %v", cmd, opts, err)
	}
	if _, _, err := parseCommandLine(io.Discard, []string{"--suite", "x.yaml", "validate"}); err == nil {
		t.Fatal("a command written after the flags must be rejected, not silently run")
	}
	cmd, opts, err = parseCommandLine(io.Discard, []string{"once", "--scenario", "usage", "--persona", "taxed", "--json"})
	if err != nil || cmd != "once" || opts.scenario != "usage" || opts.persona != "taxed" || !opts.asJSON {
		t.Fatalf("once flags: %q %+v %v", cmd, opts, err)
	}
	cmd, opts, err = parseCommandLine(io.Discard, []string{"bundle", "--url", "http://probe:8765", "--out", "b.json"})
	if err != nil || cmd != "bundle" || opts.url != "http://probe:8765" || opts.out != "b.json" {
		t.Fatalf("bundle flags: %q %+v %v", cmd, opts, err)
	}
}

func TestFetchBundle_WritesTheProbesBundle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bundle" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"version":"v1"}`))
	}))
	defer srv.Close()
	var out bytes.Buffer
	if err := fetchBundle(context.Background(), srv.URL, &out); err != nil || out.String() != `{"version":"v1"}` {
		t.Fatalf("fetchBundle = %q, %v", out.String(), err)
	}
	if err := fetchBundle(context.Background(), srv.URL+"/nope", &out); err == nil {
		t.Fatal("a non-200 answer must be an error, not a bundle")
	}
}

func TestNewClient_ToleratesATrailingReplicaAndTimesItsCalls(t *testing.T) {
	var reads int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/customers":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"cust_1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/customers/cust_1":
			if atomic.AddInt32(&reads, 1) == 1 {
				http.Error(w, `{"message":"customer not found","http_status_code":404}`, http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"id":"cust_1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cfg := &e2eprobe.Config{APIHost: srv.URL, APIKey: "key"}
	client, facts := newClient(context.Background(), cfg, logger.Noop())
	var out map[string]any
	if err := client.Raw().Do(context.Background(), http.MethodPost, "/customers", map[string]any{"external_id": "x"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := client.Raw().Do(context.Background(), http.MethodGet, "/customers/cust_1", nil, &out); err != nil {
		t.Fatalf("a read right after the probe's write is retried while the replica catches up: %v", err)
	}
	// Any real call takes longer than a nanosecond, so an untimed client shows here.
	timed, slow := e2eprobe.WithSlowCalls(context.Background(), time.Nanosecond)
	if err := client.Raw().Do(timed, http.MethodGet, "/customers/cust_1", nil, &out); err != nil {
		t.Fatal(err)
	}
	if got := slow.Judge(e2eprobe.Pass()); got.Step != "slow_call" {
		t.Fatalf("the shipped client must time its calls, got %+v", got)
	}
	if got := facts(); got["reads retried after a write"] != "1" {
		t.Fatalf("the digest learns what the guard did: %v", got)
	}
}

func TestProbeIdentity_RegionThenHostAndTheAPIsTenantOverTheConfiguredOne(t *testing.T) {
	cat := newCatalog()
	cfg := &e2eprobe.Config{APIHost: "https://api-dev.cloud.flexprice.io/v1", TenantID: "aws-prod-aps1", EnvironmentID: "env_stale"}
	rt, err := newRuntime(cat, cfg, suite.Default(), probetest.New(), logger.Noop(), "run-test", runtimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	identity := probeIdentity(cfg, rt.world)
	if got := identity(); got.Where() != "api-dev.cloud.flexprice.io" || got.TenantID != "aws-prod-aps1" || got.EnvironmentID != "env_stale" {
		t.Fatalf("before provisioning the configured ids are all that is known, got %+v", got)
	}
	if err := rt.world.Provision(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := identity(); got.TenantID != probetest.TenantID || got.EnvironmentID != probetest.EnvironmentID {
		t.Fatalf("the tenant and environment the API answers with win over configured ones, which go stale, got %+v", got)
	}
	cfg.Region = "staging-mumbai"
	if got := identity(); got.Where() != "staging-mumbai" {
		t.Fatalf("the configured region names the place, got %+v", got)
	}
}

func TestPrintResult_NamesSetupNeeds(t *testing.T) {
	var out bytes.Buffer
	printResult(&out, suite.Binding{Scenario: "preflight"}, e2eprobe.SetupNeeded("preflight", []string{"setting x is false; enable it"}, nil))
	if !strings.HasPrefix(out.String(), "preflight: SETUP NEEDED at preflight") || !strings.Contains(out.String(), "  - setting x is false; enable it") {
		t.Fatalf("output = %q", out.String())
	}
}
