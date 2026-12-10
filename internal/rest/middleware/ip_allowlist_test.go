package middleware

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/secret"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSecretService struct {
	service.SecretService
	keys map[string]*secret.Secret
}

func (f *fakeSecretService) VerifyAPIKey(_ context.Context, apiKey string) (*secret.Secret, error) {
	if s, ok := f.keys[apiKey]; ok {
		return s, nil
	}
	return nil, ierr.NewError("invalid API key").Mark(ierr.ErrValidation)
}

func newIPAllowlistRouter(t *testing.T, trusted []string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	cfg := &config.Configuration{
		Auth: config.AuthConfig{
			Provider: types.AuthProviderFlexprice,
			Secret:   testSecret,
			APIKey:   config.APIKeyConfig{Header: "x-api-key"},
		},
		Server: config.ServerConfig{TrustedProxies: trusted},
	}
	dbKey := func(id string, cidrs []string) *secret.Secret {
		return &secret.Secret{
			ID:            id,
			Type:          types.SecretTypePrivateKey,
			EnvironmentID: "env_dev",
			UserID:        "usr_dev",
			Roles:         []string{types.RoleSuperAdmin.String()},
			AllowedCIDRs:  cidrs,
			BaseModel:     types.BaseModel{TenantID: "t_tenant1", Status: types.StatusPublished},
		}
	}
	secrets := &fakeSecretService{keys: map[string]*secret.Secret{
		"sk_allowlisted": dbKey("secret_allowlisted", []string{"203.0.113.0/24", "2001:db8::/32"}),
		"sk_open":        dbKey("secret_open", nil),
	}}

	log := newTestLogger(t)
	r := gin.New()
	require.NoError(t, ConfigureClientIP(r, trusted))
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	v1 := r.Group("/v1", AuthenticateMiddleware(cfg, secrets, newTestEnvironmentRepo(), newTestUserRepo(), log))
	v1.POST("/events", ok)
	v1.GET("/customers", ok)
	v1.PATCH("/secrets/api/keys/:id", ok)
	r.Group("/admin", APIKeyAuthMiddleware(cfg, secrets, newTestEnvironmentRepo(), log)).GET("/tenants", ok)
	return r
}

func TestAPIKeyIPAllowlist(t *testing.T) {
	tests := []struct {
		name       string
		trusted    []string
		unset      bool
		method     string
		path       string
		apiKey     string
		jwt        bool
		remoteAddr string
		xff        string
		xRealIP    string
		wantCode   int
		wantIP     string
		wantBody   string
	}{
		{name: "unresolved ip fails closed", trusted: []string{"192.0.2.0/24"}, method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "10.1.2.3:1234", xff: "203.0.113.9", wantCode: http.StatusForbidden},
		{name: "allowed v4", method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "203.0.113.9:1234", wantCode: http.StatusOK},
		{name: "allowed v6", method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "[2001:db8::5]:1234", wantCode: http.StatusOK},
		{name: "other ip denied", method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "198.51.100.7:1234", wantCode: http.StatusForbidden},
		{name: "spoofed xff from untrusted peer denied", method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "198.51.100.7:1234", xff: "203.0.113.9", wantCode: http.StatusForbidden},
		{name: "xff via trusted proxy allowed", trusted: []string{"10.0.0.0/8"}, method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "10.1.2.3:1234", xff: "203.0.113.9", wantCode: http.StatusOK},
		{name: "spoofed left xff via trusted proxy denied", trusted: []string{"10.0.0.0/8"}, method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "10.1.2.3:1234", xff: "203.0.113.9, 198.51.100.7", wantCode: http.StatusForbidden, wantIP: "198.51.100.7"},
		{name: "x-real-ip via trusted proxy ignored", trusted: []string{"10.0.0.0/8"}, method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "10.1.2.3:1234", xRealIP: "203.0.113.9", wantCode: http.StatusForbidden},
		{name: "key without allowlist passes", method: http.MethodPost, path: "/v1/events", apiKey: "sk_open", remoteAddr: "198.51.100.7:1234", wantCode: http.StatusOK},
		{name: "jwt passes", method: http.MethodPost, path: "/v1/events", jwt: true, remoteAddr: "198.51.100.7:1234", wantCode: http.StatusOK},
		{name: "non-ingest route denied", method: http.MethodGet, path: "/v1/customers", apiKey: "sk_allowlisted", remoteAddr: "198.51.100.7:1234", wantCode: http.StatusForbidden},
		{name: "key cannot clear own allowlist", method: http.MethodPatch, path: "/v1/secrets/api/keys/secret_allowlisted", apiKey: "sk_allowlisted", remoteAddr: "198.51.100.7:1234", wantCode: http.StatusForbidden},
		{name: "api-key-only middleware denied", method: http.MethodGet, path: "/admin/tenants", apiKey: "sk_allowlisted", remoteAddr: "198.51.100.7:1234", wantCode: http.StatusForbidden},
		{name: "unset proxies deny allowlisted key", unset: true, method: http.MethodPost, path: "/v1/events", apiKey: "sk_allowlisted", remoteAddr: "203.0.113.9:1234", wantCode: http.StatusForbidden, wantBody: `{"error":"IP allowlist cannot be enforced: server.trusted_proxies is not configured"}`},
		{name: "unset proxies pass open key", unset: true, method: http.MethodPost, path: "/v1/events", apiKey: "sk_open", remoteAddr: "198.51.100.7:1234", xff: "203.0.113.9", wantCode: http.StatusOK},
		{name: "api-key-only middleware allowed", method: http.MethodGet, path: "/admin/tenants", apiKey: "sk_allowlisted", remoteAddr: "203.0.113.9:1234", wantCode: http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			trusted := tc.trusted
			if trusted == nil && !tc.unset {
				trusted = []string{"10.0.0.0/8"}
			}
			r := newIPAllowlistRouter(t, trusted)
			w := httptest.NewRecorder()
			req, _ := http.NewRequest(tc.method, tc.path, nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.apiKey != "" {
				req.Header.Set("x-api-key", tc.apiKey)
			}
			if tc.jwt {
				req.Header.Set("Authorization", "Bearer "+makeJWT(t, "t_tenant1", "usr_dev", "env_dev", 1))
			}
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xRealIP != "" {
				req.Header.Set("X-Real-IP", tc.xRealIP)
			}
			r.ServeHTTP(w, req)

			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			if tc.wantBody != "" {
				assert.JSONEq(t, tc.wantBody, w.Body.String())
			} else if tc.wantCode == http.StatusForbidden {
				wantIP := tc.wantIP
				if wantIP == "" {
					wantIP, _, _ = net.SplitHostPort(tc.remoteAddr)
				}
				assert.JSONEq(t, `{"error":"request IP `+wantIP+` is not allowed for this API key"}`, w.Body.String())
			}
		})
	}
}

func TestConfigureClientIPRejectsInvalidProxies(t *testing.T) {
	for _, entry := range []string{"0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96", "not-an-ip", "10.0.0.0/33"} {
		assert.Error(t, ConfigureClientIP(gin.New(), []string{entry}), entry)
	}
	assert.NoError(t, ConfigureClientIP(gin.New(), []string{"10.0.0.0/8", "192.0.2.1", "2001:db8::/32", "::ffff:10.0.0.0/104"}))
	assert.NoError(t, ConfigureClientIP(gin.New(), nil))
}

func TestConfigureClientIPUnsetKeepsGinDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	require.NoError(t, ConfigureClientIP(r, nil))
	r.GET("/ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	r.ServeHTTP(w, req)
	assert.Equal(t, "203.0.113.9", w.Body.String())
}
