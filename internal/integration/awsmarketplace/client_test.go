package awsmarketplace

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type capturedSTSRequest struct {
	authHeader    string
	securityToken string
	form          url.Values
}

func newFakeSTSServer(t *testing.T, handler func(w http.ResponseWriter, req capturedSTSRequest)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		handler(w, capturedSTSRequest{
			authHeader:    r.Header.Get("Authorization"),
			securityToken: r.Header.Get("X-Amz-Security-Token"),
			form:          r.PostForm,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeAssumeRoleResponse(w http.ResponseWriter, accessKey, secretKey, sessionToken string) {
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	w.Header().Set("Content-Type", "text/xml")
	_, _ = w.Write([]byte(fmt.Sprintf(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>%s</AccessKeyId>
      <SecretAccessKey>%s</SecretAccessKey>
      <SessionToken>%s</SessionToken>
      <Expiration>%s</Expiration>
    </Credentials>
    <AssumedRoleUser>
      <AssumedRoleId>AROAEXAMPLE:flexprice-marketplace-metering</AssumedRoleId>
      <Arn>arn:aws:sts::123456789012:assumed-role/marketplace-role/flexprice-marketplace-metering</Arn>
    </AssumedRoleUser>
  </AssumeRoleResult>
</AssumeRoleResponse>`, accessKey, secretKey, sessionToken, exp)))
}

func newFakeECSCredServer(t *testing.T, accessKey, secretKey, token string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"AccessKeyId":     accessKey,
			"SecretAccessKey": secretKey,
			"Token":           token,
			"Expiration":      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setupFakeECSTaskRoleEnv(t *testing.T, accessKey, secretKey, token string) {
	t.Helper()
	ecsSrv := newFakeECSCredServer(t, accessKey, secretKey, token)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/missing-config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/missing-credentials")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
	t.Setenv("AWS_ROLE_ARN", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "")
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "")
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", ecsSrv.URL)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func TestAssumeRole_ConfigValidation(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.AWSMarketplaceConfig
	}{
		{
			name: "empty config fails fast without ambient lookup",
			cfg:  config.AWSMarketplaceConfig{},
		},
		{
			name: "region without static keys and unset source fails",
			cfg: config.AWSMarketplaceConfig{
				Region: "us-east-1",
			},
		},
		{
			name: "ambient without region fails",
			cfg: config.AWSMarketplaceConfig{
				CredentialSource: config.CredentialSourceAmbient,
			},
		},
		{
			name: "invalid credential source fails",
			cfg: config.AWSMarketplaceConfig{
				Region:           "us-east-1",
				CredentialSource: "unknown",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &client{
				cfg:    tt.cfg,
				logger: logger.NewNoopLogger(),
			}

			_, err := c.AssumeRole(context.Background(), "arn:aws:iam::123456789012:role/tenant", "ext-123", 15*time.Minute)
			require.Error(t, err)
		})
	}
}

func TestAssumeRole_StaticAndAmbientCredentials(t *testing.T) {
	const (
		roleARN    = "arn:aws:iam::123456789012:role/tenant-marketplace"
		externalID = "ext-tenant-42"
	)

	tests := []struct {
		name              string
		cfg               config.AWSMarketplaceConfig
		setupEnv          func(t *testing.T)
		wantCallerKeyID   string
		wantCallerSession string
	}{
		{
			name: "static credentials when credential_source is unset",
			cfg: config.AWSMarketplaceConfig{
				Region:          "us-east-1",
				AccessKeyID:     "AKIASTATICCALLER",
				SecretAccessKey: "static-secret",
			},
			wantCallerKeyID:   "AKIASTATICCALLER",
			wantCallerSession: "",
		},
		{
			name: "static credentials with explicit credential_source=static",
			cfg: config.AWSMarketplaceConfig{
				Region:           "us-east-1",
				CredentialSource: config.CredentialSourceStatic,
				AccessKeyID:      "ASIASTATICCALLER",
				SecretAccessKey:  "static-secret",
				SessionToken:     "static-session-tok",
			},
			wantCallerKeyID:   "ASIASTATICCALLER",
			wantCallerSession: "static-session-tok",
		},
		{
			name: "ambient credentials resolved from ECS task role endpoint",
			cfg: config.AWSMarketplaceConfig{
				Region:           "us-east-1",
				CredentialSource: config.CredentialSourceAmbient,
			},
			setupEnv: func(t *testing.T) {
				setupFakeECSTaskRoleEnv(t, "ASIATASKROLEKEY", "task-role-secret", "task-role-token")
			},
			wantCallerKeyID:   "ASIATASKROLEKEY",
			wantCallerSession: "task-role-token",
		},
		{
			name: "explicit ambient ignores static keys when both are configured",
			cfg: config.AWSMarketplaceConfig{
				Region:           "us-east-1",
				CredentialSource: config.CredentialSourceAmbient,
				AccessKeyID:      "AKIAIGNORED",
				SecretAccessKey:  "ignored-secret",
			},
			setupEnv: func(t *testing.T) {
				setupFakeECSTaskRoleEnv(t, "ASIATASKWINS", "task-role-secret", "task-wins-token")
			},
			wantCallerKeyID:   "ASIATASKWINS",
			wantCallerSession: "task-wins-token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setupEnv != nil {
				tt.setupEnv(t)
			}

			var captured capturedSTSRequest
			stsSrv := newFakeSTSServer(t, func(w http.ResponseWriter, req capturedSTSRequest) {
				captured = req
				writeAssumeRoleResponse(w, "ASIAASSUMEDKEY", "assumed-secret", "assumed-token")
			})

			c := &client{
				cfg:         tt.cfg,
				stsEndpoint: stsSrv.URL,
				logger:      logger.NewNoopLogger(),
			}

			creds, err := c.AssumeRole(context.Background(), roleARN, externalID, 15*time.Minute)
			require.NoError(t, err)

			assert.Equal(t, "ASIAASSUMEDKEY", creds.AccessKeyID)
			assert.Equal(t, "assumed-secret", creds.SecretAccessKey)
			assert.Equal(t, "assumed-token", creds.SessionToken)

			assert.True(t, strings.Contains(captured.authHeader, "Credential="+tt.wantCallerKeyID+"/"),
				"expected STS request signed by %q, got Authorization: %q", tt.wantCallerKeyID, captured.authHeader)
			assert.Equal(t, tt.wantCallerSession, captured.securityToken)
			assert.Equal(t, roleARN, captured.form.Get("RoleArn"))
			assert.Equal(t, externalID, captured.form.Get("ExternalId"))
			assert.Equal(t, "flexprice-marketplace-metering", captured.form.Get("RoleSessionName"))
		})
	}
}

func TestAssumeRole_RedactsSecretsOnError(t *testing.T) {
	const (
		roleARN    = "arn:aws:iam::123456789012:role/secret-tenant-role"
		externalID = "secret-ext-id-99"
	)

	stsSrv := newFakeSTSServer(t, func(w http.ResponseWriter, req capturedSTSRequest) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(fmt.Sprintf(`<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <Error>
    <Type>Sender</Type>
    <Code>AccessDenied</Code>
    <Message>User is not authorized to perform sts:AssumeRole on %s with ExternalId %s</Message>
  </Error>
</ErrorResponse>`, roleARN, externalID)))
	})

	setupFakeECSTaskRoleEnv(t, "ASIATASKROLE", "task-secret", "task-token")

	c := &client{
		cfg: config.AWSMarketplaceConfig{
			Region:           "us-east-1",
			CredentialSource: config.CredentialSourceAmbient,
		},
		stsEndpoint: stsSrv.URL,
		logger:      logger.NewNoopLogger(),
	}

	_, err := c.AssumeRole(context.Background(), roleARN, externalID, 15*time.Minute)
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err), "403 STS AccessDenied must be classified as ErrValidation: %v", err)
	assert.NotContains(t, err.Error(), roleARN)
	assert.NotContains(t, err.Error(), externalID)
	assert.Contains(t, err.Error(), "AccessDenied")
}

func TestAssumeRole_TransportAndServerErrorsAreNotValidation(t *testing.T) {
	tests := []struct {
		name      string
		setupAddr func(t *testing.T) string
	}{
		{
			name: "STS 503 outage is ErrHTTPClient, not ErrValidation",
			setupAddr: func(t *testing.T) string {
				srv := newFakeSTSServer(t, func(w http.ResponseWriter, _ capturedSTSRequest) {
					w.WriteHeader(http.StatusServiceUnavailable)
				})
				return srv.URL
			},
		},
		{
			name: "unreachable STS transport error is ErrHTTPClient, not ErrValidation",
			setupAddr: func(t *testing.T) string {
				srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				addr := srv.URL
				srv.Close()
				return addr
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupFakeECSTaskRoleEnv(t, "ASIATASKROLE", "task-secret", "task-token")
			c := &client{
				cfg: config.AWSMarketplaceConfig{
					Region:           "us-east-1",
					CredentialSource: config.CredentialSourceAmbient,
				},
				stsEndpoint: tt.setupAddr(t),
				logger:      logger.NewNoopLogger(),
			}

			_, err := c.AssumeRole(context.Background(), "arn:aws:iam::123456789012:role/tenant", "ext-123", 15*time.Minute)
			require.Error(t, err)
			assert.True(t, ierr.IsHTTPClient(err), "expected ErrHTTPClient, got: %v", err)
			assert.False(t, ierr.IsValidation(err), "transport/5xx failure must not be marked ErrValidation: %v", err)
		})
	}
}
