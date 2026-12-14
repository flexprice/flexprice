package gcpmarketplace

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2/google/externalaccount"
)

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

func TestAwsSecurityCredentials_ConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		awsCfg  config.AWSMarketplaceConfig
		roleArn string
	}{
		{
			name:    "empty aws config fails",
			awsCfg:  config.AWSMarketplaceConfig{},
			roleArn: "arn:aws:iam::123456789012:role/flexprice-gcp-metering",
		},
		{
			name: "ambient without region fails",
			awsCfg: config.AWSMarketplaceConfig{
				CredentialSource: config.CredentialSourceAmbient,
			},
			roleArn: "arn:aws:iam::123456789012:role/flexprice-gcp-metering",
		},
		{
			name: "missing gcp metering role fails",
			awsCfg: config.AWSMarketplaceConfig{
				Region:           "us-east-1",
				CredentialSource: config.CredentialSourceAmbient,
			},
			roleArn: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &client{
				awsCfg:  tt.awsCfg,
				roleArn: tt.roleArn,
				region:  tt.awsCfg.Region,
				logger:  logger.NewNoopLogger(),
			}

			_, err := c.AwsSecurityCredentials(context.Background(), externalaccount.SupplierOptions{})
			require.Error(t, err)
		})
	}
}

func TestAwsSecurityCredentials_StaticAndAmbientCaching(t *testing.T) {
	const roleARN = "arn:aws:iam::123456789012:role/flexprice-gcp-metering"

	tests := []struct {
		name              string
		awsCfg            config.AWSMarketplaceConfig
		setupEnv          func(t *testing.T)
		wantCallerKeyID   string
		wantCallerSession string
	}{
		{
			name: "static credentials",
			awsCfg: config.AWSMarketplaceConfig{
				Region:          "us-east-1",
				AccessKeyID:     "AKIASTATICGCP",
				SecretAccessKey: "static-secret",
			},
			wantCallerKeyID:   "AKIASTATICGCP",
			wantCallerSession: "",
		},
		{
			name: "ambient credentials from ECS task role",
			awsCfg: config.AWSMarketplaceConfig{
				Region:           "us-east-1",
				CredentialSource: config.CredentialSourceAmbient,
			},
			setupEnv: func(t *testing.T) {
				setupFakeECSTaskRoleEnv(t, "ASIATASKROLE", "task-secret", "task-token")
			},
			wantCallerKeyID:   "ASIATASKROLE",
			wantCallerSession: "task-token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setupEnv != nil {
				tt.setupEnv(t)
			}

			var stsCalls atomic.Int32
			var lastAuthHeader, lastToken, lastRoleARN string
			stsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stsCalls.Add(1)
				require.NoError(t, r.ParseForm())
				lastAuthHeader = r.Header.Get("Authorization")
				lastToken = r.Header.Get("X-Amz-Security-Token")
				lastRoleARN = r.PostForm.Get("RoleArn")

				exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
				w.Header().Set("Content-Type", "text/xml")
				_, _ = w.Write([]byte(fmt.Sprintf(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIAGCPASSUMED</AccessKeyId>
      <SecretAccessKey>gcp-assumed-secret</SecretAccessKey>
      <SessionToken>gcp-assumed-token</SessionToken>
      <Expiration>%s</Expiration>
    </Credentials>
    <AssumedRoleUser>
      <AssumedRoleId>AROAEXAMPLE:flexprice-gcp-marketplace-metering</AssumedRoleId>
      <Arn>arn:aws:sts::123456789012:assumed-role/flexprice-gcp-metering/flexprice-gcp-marketplace-metering</Arn>
    </AssumedRoleUser>
  </AssumeRoleResult>
</AssumeRoleResponse>`, exp)))
			}))
			t.Cleanup(stsSrv.Close)

			c := &client{
				awsCfg:      tt.awsCfg,
				roleArn:     roleARN,
				region:      tt.awsCfg.Region,
				stsEndpoint: stsSrv.URL,
				logger:      logger.NewNoopLogger(),
			}

			first, err := c.AwsSecurityCredentials(context.Background(), externalaccount.SupplierOptions{})
			require.NoError(t, err)
			assert.Equal(t, "ASIAGCPASSUMED", first.AccessKeyID)
			assert.Equal(t, "gcp-assumed-secret", first.SecretAccessKey)
			assert.Equal(t, "gcp-assumed-token", first.SessionToken)

			second, err := c.AwsSecurityCredentials(context.Background(), externalaccount.SupplierOptions{})
			require.NoError(t, err)
			assert.Equal(t, first, second)

			assert.Equal(t, int32(1), stsCalls.Load(), "assumed credentials should be cached across calls")
			assert.True(t, strings.Contains(lastAuthHeader, "Credential="+tt.wantCallerKeyID+"/"),
				"expected STS request signed by %q, got Authorization: %q", tt.wantCallerKeyID, lastAuthHeader)
			assert.Equal(t, tt.wantCallerSession, lastToken)
			assert.Equal(t, roleARN, lastRoleARN)
		})
	}
}
