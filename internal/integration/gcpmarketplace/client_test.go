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
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google/externalaccount"
	"google.golang.org/api/option"
	servicecontrol "google.golang.org/api/servicecontrol/v1"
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

func TestWifSession_PlatformCredentialFailureStaysSystem(t *testing.T) {
	wifConfig := `{"type":"external_account","audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/aws","service_account_impersonation_url":"https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken"}`

	tests := []struct {
		name    string
		awsCfg  config.AWSMarketplaceConfig
		roleArn string
	}{
		{
			name:    "flexprice aws credentials missing",
			awsCfg:  config.AWSMarketplaceConfig{},
			roleArn: "arn:aws:iam::123456789012:role/flexprice-gcp-metering",
		},
		{
			name: "flexprice gcp metering role missing",
			awsCfg: config.AWSMarketplaceConfig{
				Region:           "us-east-1",
				CredentialSource: config.CredentialSourceAmbient,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &client{awsCfg: tt.awsCfg, roleArn: tt.roleArn, region: tt.awsCfg.Region, logger: logger.NewNoopLogger()}

			_, err := c.WifSession(context.Background(), wifConfig)
			require.Error(t, err)
			assert.True(t, ierr.IsSystem(err), "a platform credential failure must not read as the tenant's: %v", err)
		})
	}
}

func TestWifSession_ErrorProvenance(t *testing.T) {
	stsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(fmt.Sprintf(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIAGCP</AccessKeyId>
      <SecretAccessKey>secret</SecretAccessKey>
      <SessionToken>token</SessionToken>
      <Expiration>%s</Expiration>
    </Credentials>
  </AssumeRoleResult>
</AssumeRoleResponse>`, exp)))
	}))
	t.Cleanup(stsSrv.Close)

	tests := []struct {
		name           string
		setupTokenURL  func(t *testing.T) string
		wantValidation bool
	}{
		{
			name: "400 WIF rejection is ErrValidation",
			setupTokenURL: func(t *testing.T) string {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_target"}`))
				}))
				t.Cleanup(srv.Close)
				return srv.URL
			},
			wantValidation: true,
		},
		{
			name: "503 WIF outage is ErrHTTPClient, not ErrValidation",
			setupTokenURL: func(t *testing.T) string {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`unavailable`))
				}))
				t.Cleanup(srv.Close)
				return srv.URL
			},
		},
		{
			name: "transport failure is ErrHTTPClient, not ErrValidation",
			setupTokenURL: func(t *testing.T) string {
				srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				addr := srv.URL
				srv.Close()
				return addr
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokenURL := tt.setupTokenURL(t)
			wifConfig := fmt.Sprintf(`{"type":"external_account","audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/aws","token_url":%q,"service_account_impersonation_url":"https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken"}`, tokenURL)

			c := &client{
				awsCfg: config.AWSMarketplaceConfig{
					Region:          "us-east-1",
					AccessKeyID:     "AKIATEST",
					SecretAccessKey: "secret",
				},
				roleArn:     "arn:aws:iam::123456789012:role/flexprice-gcp-metering",
				region:      "us-east-1",
				stsEndpoint: stsSrv.URL,
				logger:      logger.NewNoopLogger(),
			}

			ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: 2 * time.Second})
			_, err := c.WifSession(ctx, wifConfig)
			require.Error(t, err)
			if tt.wantValidation {
				assert.True(t, ierr.IsValidation(err), "expected ErrValidation, got: %v", err)
			} else {
				assert.True(t, ierr.IsHTTPClient(err), "expected ErrHTTPClient, got: %v", err)
				assert.False(t, ierr.IsValidation(err), "transport/5xx must not be marked ErrValidation: %v", err)
			}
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

func TestReport_SendsValueAsTheMetricValueType(t *testing.T) {
	tests := []struct {
		name          string
		valueType     types.GCPMetricValueType
		wantMetric    map[string]any
		wantErr       bool
		wantNoRequest bool
	}{
		{
			name:       "int64 metric gets int64Value",
			valueType:  types.GCPMetricValueTypeInt64,
			wantMetric: map[string]any{"int64Value": "288"},
		},
		{
			name:       "double metric gets doubleValue",
			valueType:  types.GCPMetricValueTypeDouble,
			wantMetric: map[string]any{"doubleValue": float64(288)},
		},
		{
			name:          "unknown value type is refused before sending",
			valueType:     types.GCPMetricValueType("STRING"),
			wantErr:       true,
			wantNoRequest: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			var sentMetric map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var body struct {
					Operations []struct {
						MetricValueSets []struct {
							MetricValues []map[string]any `json:"metricValues"`
						} `json:"metricValueSets"`
					} `json:"operations"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				sentMetric = body.Operations[0].MetricValueSets[0].MetricValues[0]
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)

			svc, err := servicecontrol.NewService(context.Background(),
				option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()))
			require.NoError(t, err)

			c := &client{}
			res, err := c.Report(context.Background(), svc, UsageReportInput{
				ServiceName: "svc.example.com",
				ConsumerID:  "project_number:1",
				MetricName:  "svc.example.com/usage_fee",
				ValueType:   tt.valueType,
				ValueCents:  288,
				OperationID: "op-1",
				StartTime:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
				EndTime:     time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC),
			})

			if tt.wantNoRequest {
				assert.Zero(t, requests.Load())
			}
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.True(t, res.Accepted)
			assert.Equal(t, tt.wantMetric, sentMetric)
		})
	}
}
