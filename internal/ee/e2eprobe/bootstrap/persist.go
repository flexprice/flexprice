package bootstrap

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SecretIDKey is the Secret field holding the minted key's secret id, so a
// later boot can revoke the key it is replacing.
const SecretIDKey = "secret-id"

// SecretStore persists the minted credential between restarts.
type SecretStore interface {
	Read(ctx context.Context, namespace, name, key string) (apiKey, secretID string, err error)
	Write(ctx context.Context, namespace, name, key string, creds *Credentials) error
}

const (
	serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	patchContentType  = "application/strategic-merge-patch+json"
	maxResponseBytes  = 16 << 20
)

// client-go is too heavy for two calls
type k8sStore struct {
	baseURL   string
	tokenPath string
	client    *http.Client
}

// NewK8sStore builds a store from the pod's in-cluster config. The bool
// reports whether we are in a cluster at all: outside one (make run-e2eprobe,
// plain Docker) there is no Secret to write, which is not an error.
func NewK8sStore() (SecretStore, bool, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, false, nil
	}
	if _, err := os.Stat(filepath.Join(serviceAccountDir, "token")); err != nil {
		return nil, false, nil
	}
	caPEM, err := os.ReadFile(filepath.Join(serviceAccountDir, "ca.crt"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, true, fmt.Errorf("read cluster CA: %w", err)
	}
	return &k8sStore{
		baseURL:   "https://" + net.JoinHostPort(host, port),
		tokenPath: filepath.Join(serviceAccountDir, "token"),
		client:    newAPIServerClient(caPEM),
	}, true, nil
}

// newAPIServerClient verifies the apiserver against caPEM, or the system
// roots when the pod mounts no CA. It keeps proxy settings from the env.
func newAPIServerClient(caPEM []byte) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	pool := x509.NewCertPool()
	if pool.AppendCertsFromPEM(caPEM) {
		tlsConfig.RootCAs = pool
	}
	transport.TLSClientConfig = tlsConfig
	return &http.Client{Timeout: 30 * time.Second, Transport: transport}
}

func (s *k8sStore) do(ctx context.Context, method, namespace, name, contentType string, body []byte) ([]byte, error) {
	token, err := os.ReadFile(s.tokenPath)
	if err != nil {
		return nil, fmt.Errorf("read service account token: %w", err)
	}
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", s.baseURL, neturl.PathEscape(namespace), neturl.PathEscape(name))
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBytes {
		return nil, fmt.Errorf("apiserver response exceeds %d bytes", maxResponseBytes)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("apiserver returned %s", resp.Status)
	}
	return data, nil
}

func (s *k8sStore) Read(ctx context.Context, namespace, name, key string) (string, string, error) {
	data, err := s.do(ctx, http.MethodGet, namespace, name, "", nil)
	if err != nil {
		return "", "", fmt.Errorf("read secret %s/%s: %w", namespace, name, err)
	}
	var secret struct {
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(data, &secret); err != nil {
		return "", "", fmt.Errorf("decode secret %s/%s: %w", namespace, name, err)
	}
	return string(secret.Data[key]), string(secret.Data[SecretIDKey]), nil
}

// Write patches only the fields it owns. A strategic-merge patch leaves any
// other key an operator added intact and avoids a read-modify-write conflict
// loop; stringData lets the apiserver do the base64 encoding.
func (s *k8sStore) Write(ctx context.Context, namespace, name, key string, creds *Credentials) error {
	patch, err := json.Marshal(map[string]any{
		"stringData": map[string]string{
			key:         creds.APIKey(),
			SecretIDKey: creds.SecretID(),
		},
	})
	if err != nil {
		return fmt.Errorf("encode patch: %w", err)
	}
	if _, err := s.do(ctx, http.MethodPatch, namespace, name, patchContentType, patch); err != nil {
		return fmt.Errorf("patch secret %s/%s: %w", namespace, name, err)
	}
	return nil
}

// fileStore keeps the minted key in a private file for probes outside a
// cluster, so a restart or a second command reuses it instead of minting again.
type fileStore struct {
	path string
}

type storedKey struct {
	APIKey   string `json:"api_key"`
	SecretID string `json:"secret_id"`
}

// NewFileStore returns a store at path; an empty path is no store.
func NewFileStore(path string) SecretStore {
	if path == "" {
		return nil
	}
	return &fileStore{path: path}
}

func (s *fileStore) Read(_ context.Context, _, _, _ string) (string, string, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read bootstrap file %s: %w", s.path, err)
	}
	var k storedKey
	if err := json.Unmarshal(data, &k); err != nil {
		return "", "", fmt.Errorf("decode bootstrap file %s: %w", s.path, err)
	}
	return k.APIKey, k.SecretID, nil
}

func (s *fileStore) Write(_ context.Context, _, _, _ string, creds *Credentials) error {
	data, err := json.Marshal(storedKey{APIKey: creds.APIKey(), SecretID: creds.SecretID()})
	if err != nil {
		return fmt.Errorf("encode bootstrap file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("bootstrap file dir: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write bootstrap file: %w", err)
	}
	return os.Rename(tmp, s.path)
}
