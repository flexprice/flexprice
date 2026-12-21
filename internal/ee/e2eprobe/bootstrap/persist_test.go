package bootstrap

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestK8sStore(t *testing.T, h http.HandlerFunc) *k8sStore {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("tok-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &k8sStore{baseURL: srv.URL, tokenPath: tokenPath, client: srv.Client()}
}

func TestK8sStore_WriteUsesStringData(t *testing.T) {
	var gotMethod, gotPath, gotType, gotAuth string
	var gotBody []byte
	store := newTestK8sStore(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotType = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte("{}"))
	})

	creds := &Credentials{apiKey: "sk_minted", secretID: "secret_1"}
	if err := store.Write(context.Background(), "flexprice", "probe-bootstrap", "api-key", creds); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	if gotMethod != http.MethodPatch || gotPath != "/api/v1/namespaces/flexprice/secrets/probe-bootstrap" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotType != patchContentType {
		t.Errorf("content type = %q, want strategic merge patch", gotType)
	}
	if gotAuth != "Bearer tok-1" {
		t.Errorf("auth = %q", gotAuth)
	}
	raw := string(gotBody)
	for _, want := range []string{"stringData", "sk_minted", "secret_1"} {
		if !strings.Contains(raw, want) {
			t.Errorf("patch missing %q; got: %s", want, raw)
		}
	}
}

func TestK8sStore_ReadReturnsExistingKey(t *testing.T) {
	store := newTestK8sStore(t, func(w http.ResponseWriter, _ *http.Request) {
		body, _ := json.Marshal(map[string]any{"data": map[string][]byte{
			"api-key":   []byte("sk_existing"),
			SecretIDKey: []byte("secret_old"),
		}})
		_, _ = w.Write(body)
	})

	apiKey, secretID, err := store.Read(context.Background(), "flexprice", "probe-bootstrap", "api-key")
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if apiKey != "sk_existing" {
		t.Errorf("api key = %q, want sk_existing", apiKey)
	}
	if secretID != "secret_old" {
		t.Errorf("secret id = %q, want secret_old", secretID)
	}
}

func TestK8sStore_ReadEmptyKeyIsNotAnError(t *testing.T) {
	store := newTestK8sStore(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"api-key":""}}`))
	})

	apiKey, _, err := store.Read(context.Background(), "flexprice", "probe-bootstrap", "api-key")
	if err != nil {
		t.Fatalf("an empty key is the boot-1 state, not an error: %v", err)
	}
	if apiKey != "" {
		t.Errorf("api key = %q, want empty", apiKey)
	}
}

func TestK8sStore_ReadMissingSecretErrors(t *testing.T) {
	store := newTestK8sStore(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	if _, _, err := store.Read(context.Background(), "flexprice", "absent", "api-key"); err == nil {
		t.Fatal("expected an error when the Secret does not exist")
	}
}

func TestAPIServerClient_VerifiesTLSAgainstClusterCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	resp, err := newAPIServerClient(caPEM).Get(srv.URL)
	if err != nil {
		t.Fatalf("cluster CA must verify the apiserver: %v", err)
	}
	_ = resp.Body.Close()

	if resp, err := newAPIServerClient(nil).Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatal("an untrusted apiserver cert must be rejected, not skipped")
	}
}

func TestAPIServerClient_HonorsProxyEnv(t *testing.T) {
	transport := newAPIServerClient(nil).Transport.(*http.Transport)
	if transport.Proxy == nil {
		t.Fatal("proxy settings from the environment must be kept")
	}
}

func TestK8sStore_OversizedResponseIsExplicitError(t *testing.T) {
	store := newTestK8sStore(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, maxResponseBytes+1))
	})
	_, _, err := store.Read(context.Background(), "flexprice", "big", "api-key")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("want an explicit size error, got %v", err)
	}
}

func TestFileStore_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "e2eprobe-bootstrap.json")
	store := NewFileStore(path)
	ctx := context.Background()
	if key, id, err := store.Read(ctx, "", "", ""); err != nil || key != "" || id != "" {
		t.Fatalf("a missing file is an empty store, got %q %q %v", key, id, err)
	}
	if err := store.Write(ctx, "", "", "", &Credentials{apiKey: "sk_file", secretID: "secret_9"}); err != nil {
		t.Fatal(err)
	}
	key, id, err := store.Read(ctx, "", "", "")
	if err != nil || key != "sk_file" || id != "secret_9" {
		t.Fatalf("read back = %q %q %v", key, id, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the key file must be private to the user, got %v %v", info, err)
	}
	if NewFileStore("") != nil {
		t.Fatal("an empty path is no store")
	}
}
