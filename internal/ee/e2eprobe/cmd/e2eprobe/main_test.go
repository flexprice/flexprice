package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/bootstrap"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/logger"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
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

func TestValidateCommand_DefaultSuiteWithRealCatalog(t *testing.T) {
	var out bytes.Buffer
	if err := validateSuite("", newCatalog(), &out); err != nil {
		t.Fatalf("the embedded suite must validate against the shipped catalog: %v", err)
	}
	if !strings.Contains(out.String(), "48 bindings") || !strings.Contains(out.String(), "65472 events/day") {
		t.Errorf("summary = %q", out.String())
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

func TestNewClient_ToleratesAReplicaTrailingTheProbesOwnWrite(t *testing.T) {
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
