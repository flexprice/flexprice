// Package gcpmarketplace wraps the GCP calls the marketplace integration needs: a Workload Identity
// Federation token exchange (to obtain a Service Control client authenticated as a tenant's service
// account) and Service Control services.report (to report usage). Mirrors
// internal/integration/awsmarketplace in shape — AssumeRole's counterpart is WifSession,
// BatchMeterUsage's counterpart is Report.
package gcpmarketplace

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google/externalaccount"
	"google.golang.org/api/option"
	servicecontrol "google.golang.org/api/servicecontrol/v1"
)

// servicecontrolScope is the OAuth scope the Service Control API requires.
const servicecontrolScope = "https://www.googleapis.com/auth/cloud-platform" // #nosec G101 -- OAuth scope URL, not a secret

// awsSubjectTokenType is the STS token type for an AWS-sourced external account credential
// (external_account_authorized_user is a different flow; this is the one gcloud's --aws flag emits).
const awsSubjectTokenType = "urn:ietf:params:aws:token-type:aws4_request" // #nosec G101 -- field name, not a secret

// UsageReportInput is one usage record to report via services.report. ValueCents is a single whole
// number of cents — the client wraps it into metricValueSets[0].metricValues[0] as int64Value or
// doubleValue, per ValueType; callers never touch GCP's nested wire shape directly. OperationID is the idempotency key GCP de-duplicates on
// (the caller sets it to the usage record's own id, so a retry sends an identical operation).
type UsageReportInput struct {
	ServiceName string
	ConsumerID  string
	MetricName  string
	ValueType   types.GCPMetricValueType
	ValueCents  int64
	OperationID string
	StartTime   time.Time
	EndTime     time.Time
}

// ReportResult is GCP's outcome for a services.report call. Accepted mirrors AWS's "a present
// Result is not the same as accepted" discipline: services.report returns HTTP 200 even when it
// rejects the record, so Accepted is derived from len(reportErrors)==0, never from the HTTP status
// alone. ErrorCode/ErrorMessage are only meaningful when Accepted is false. OperationID echoes back
// the operation id this call actually sent (== UsageReportInput.OperationID) — the one and only
// place that value lives, so a caller storing "what we reported as" reads it from here instead of
// re-deriving it a second time from whatever it built the request with.
type ReportResult struct {
	Accepted     bool
	OperationID  string
	ErrorCode    int64
	ErrorMessage string
}

// Client is the set of GCP Marketplace operations the integration uses.
type Client interface {
	// WifSession loads a tenant's Workload Identity Federation credentials JSON and returns a
	// ready-to-use, authenticated Service Control client. It forces the token exchange immediately
	// (rather than deferring to first API use) so a broken pool/provider/binding surfaces here,
	// synchronously — this is what the connection-creation verification step relies on.
	WifSession(ctx context.Context, credentialsJSON string) (*servicecontrol.Service, error)

	// Report reports ONE record via services.report. A nil error means the call itself completed;
	// the caller must still check Accepted, since GCP returns HTTP 200 even for a rejected record.
	Report(ctx context.Context, svc *servicecontrol.Service, in UsageReportInput) (*ReportResult, error)
}

// client implements externalaccount.AwsSecurityCredentialsSupplier by assuming the shared
// flexprice-gcp-metering role using marketplace.aws.* (static keys by default, or ambient AWS
// default chain when credential_source=ambient).
type client struct {
	awsCfg      config.AWSMarketplaceConfig
	roleArn     string
	region      string
	mu          sync.Mutex
	credCache   *aws.CredentialsCache
	stsEndpoint string
	logger      *logger.Logger
}

// NewClient builds a GCP Marketplace client. Unlike awsmarketplace.Client, there is nothing
// per-tenant to inject at construction time — the AWS role assumed here is the single one shared
// across every tenant, built once from config, not passed per call.
func NewClient(conf *config.Configuration, log *logger.Logger) Client {
	awsCfg := conf.Marketplace.AWS
	gcpCfg := conf.Marketplace.GCP

	roleArn := ""
	if gcpCfg.FlexpriceAWSAccountID != "" && gcpCfg.FlexpriceAWSRoleName != "" {
		roleArn = fmt.Sprintf("arn:aws:iam::%s:role/%s", gcpCfg.FlexpriceAWSAccountID, gcpCfg.FlexpriceAWSRoleName)
	}

	return &client{
		awsCfg:  awsCfg,
		roleArn: roleArn,
		region:  awsCfg.Region,
		logger:  log,
	}
}

func (c *client) getCredCache(ctx context.Context) (*aws.CredentialsCache, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.credCache != nil {
		return c.credCache, nil
	}

	var baseCfg aws.Config
	if c.awsCfg.ResolvedCredentialSource() == config.CredentialSourceAmbient {
		var err error
		baseCfg, err = awsConfig.LoadDefaultConfig(ctx, awsConfig.WithRegion(c.awsCfg.Region))
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to load ambient AWS credentials for GCP Marketplace.").
				Mark(ierr.ErrSystem)
		}
	} else {
		baseCfg = aws.Config{
			Region: c.awsCfg.Region,
			Credentials: credentials.NewStaticCredentialsProvider(
				c.awsCfg.AccessKeyID, c.awsCfg.SecretAccessKey, c.awsCfg.SessionToken,
			),
		}
	}

	var stsOpts []func(*sts.Options)
	if c.stsEndpoint != "" {
		stsOpts = append(stsOpts, func(o *sts.Options) {
			o.BaseEndpoint = aws.String(c.stsEndpoint)
		})
	}

	stsClient := sts.NewFromConfig(baseCfg, stsOpts...)
	provider := stscreds.NewAssumeRoleProvider(stsClient, c.roleArn, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = "flexprice-gcp-marketplace-metering"
	})

	c.credCache = aws.NewCredentialsCache(provider)
	return c.credCache, nil
}

// AwsRegion implements externalaccount.AwsSecurityCredentialsSupplier.
func (c *client) AwsRegion(_ context.Context, _ externalaccount.SupplierOptions) (string, error) {
	return c.region, nil
}

// AwsSecurityCredentials implements externalaccount.AwsSecurityCredentialsSupplier.
func (c *client) AwsSecurityCredentials(ctx context.Context, _ externalaccount.SupplierOptions) (*externalaccount.AwsSecurityCredentials, error) {
	if err := c.awsCfg.Validate(); err != nil {
		return nil, err
	}
	if c.roleArn == "" {
		return nil, ierr.NewError("flexprice gcp metering role is not configured").
			WithHint("Set marketplace.gcp.flexprice_aws_account_id and marketplace.gcp.flexprice_aws_role_name.").
			Mark(ierr.ErrSystem)
	}

	cache, err := c.getCredCache(ctx)
	if err != nil {
		return nil, err
	}

	creds, err := cache.Retrieve(ctx)
	if err != nil {
		// AWS embeds the role ARN in AccessDenied text; strip only that, keep the reason verbatim.
		reason := utils.RedactSecrets(err.Error(), c.roleArn)
		c.logger.Error(ctx, "gcp marketplace failed to assume the flexprice gcp metering role",
			"region", c.awsCfg.Region,
			"credential_source", c.awsCfg.ResolvedCredentialSource(),
			"error", reason)
		return nil, ierr.NewError(reason).
			WithHint("Verify marketplace.aws credentials and the flexprice-gcp-metering role's trust policy.").
			Mark(ierr.ErrSystem)
	}

	return &externalaccount.AwsSecurityCredentials{
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: creds.SecretAccessKey,
		SessionToken:    creds.SessionToken,
	}, nil
}

// statusCapturingTransport records the last HTTP status returned during a WIF exchange so callers
// can distinguish 4xx credential rejections from transport failures and 5xx upstream outages.
type statusCapturingTransport struct {
	base       http.RoundTripper
	lastStatus atomic.Int32
}

func (t *statusCapturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.lastStatus.Store(0)
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp != nil {
		t.lastStatus.Store(int32(resp.StatusCode)) // #nosec G115 -- HTTP status codes fit in int32
	}
	return resp, err
}

func (c *client) WifSession(ctx context.Context, credentialsJSON string) (*servicecontrol.Service, error) {
	if credentialsJSON == "" {
		return nil, ierr.NewError("credentials_json is required").
			WithHint("GCP Marketplace connection requires credentials_json").
			Mark(ierr.ErrValidation)
	}

	// Only the fields needed to build the token exchange are read here. Deliberately not
	// credential_source: gcloud's --aws flag always bakes in a real EC2/ECS instance-metadata URL
	// there, which this client never uses — the AWS side of the exchange comes from
	// AwsSecurityCredentials above instead. TokenURL is optional; a config without it falls back to
	// GCP's default STS endpoint, which is what gcloud's output already points at anyway.
	var parsed struct {
		Type                           string `json:"type"`
		Audience                       string `json:"audience"`
		TokenURL                       string `json:"token_url"`
		ServiceAccountImpersonationURL string `json:"service_account_impersonation_url"`
	}
	if err := json.Unmarshal([]byte(credentialsJSON), &parsed); err != nil {
		// The parse error names the offending character/offset — credentials_json itself is never
		// part of that message, so it is safe to surface verbatim and is what makes a malformed
		// paste diagnosable.
		return nil, ierr.WithError(err).
			WithHint("GCP Marketplace credentials_json must be the JSON file generated by `gcloud iam workload-identity-pools create-cred-config`.").
			Mark(ierr.ErrValidation)
	}
	if parsed.Type != "external_account" || parsed.Audience == "" || parsed.ServiceAccountImpersonationURL == "" {
		return nil, ierr.NewError("credentials_json is not a workload identity federation config").
			WithHint("GCP Marketplace credentials_json must have \"type\": \"external_account\", plus audience and service_account_impersonation_url — paste the file generated by `gcloud iam workload-identity-pools create-cred-config`, not a service account key.").
			Mark(ierr.ErrValidation)
	}

	httpClient := http.Client{}
	if existingClient, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok && existingClient != nil {
		httpClient = *existingClient
	}
	baseTransport := httpClient.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	tracker := &statusCapturingTransport{base: baseTransport}
	httpClient.Transport = tracker
	exchangeCtx := context.WithValue(ctx, oauth2.HTTPClient, &httpClient)

	tokenSource, err := externalaccount.NewTokenSource(exchangeCtx, externalaccount.Config{
		Audience:                       parsed.Audience,
		SubjectTokenType:               awsSubjectTokenType,
		TokenURL:                       parsed.TokenURL,
		ServiceAccountImpersonationURL: parsed.ServiceAccountImpersonationURL,
		Scopes:                         []string{servicecontrolScope},
		AwsSecurityCredentialsSupplier: c,
	})
	if err != nil {
		return nil, ierr.NewError(utils.RedactSecrets(err.Error(), parsed.Audience, parsed.ServiceAccountImpersonationURL)).
			WithHint("Verify credentials_json is the file generated by `gcloud iam workload-identity-pools create-cred-config`.").
			Mark(ierr.ErrValidation)
	}

	// Flexprice's own AWS identity is checked first: the token exchange below would flatten its
	// failure into the tenant's error, and callers must tell the two apart (ErrSystem vs the tenant's).
	if _, err := c.AwsSecurityCredentials(ctx, externalaccount.SupplierOptions{}); err != nil {
		return nil, err
	}

	// Force the AWS -> GCP federated token -> service-account impersonation exchange now, so a
	// misconfigured pool/provider/binding fails here with GCP's own error rather than later at
	// report time.
	if _, err := tokenSource.Token(); err != nil {
		// GCP's error embeds the tenant's workload identity audience (project number + pool id) and
		// the service account it tried to impersonate — the GCP counterparts of AWS's role ARN. Those
		// are stripped; the reason GCP gave (status, permission denied, which binding is missing) is
		// kept verbatim.
		reason := utils.RedactSecrets(err.Error(), parsed.Audience, parsed.ServiceAccountImpersonationURL, c.roleArn)
		c.logger.Error(ctx, "gcp marketplace wif exchange failed", "error", reason)
		// Only a 4xx response from GCP STS / IAM Credentials means the tenant's WIF config was
		// rejected; transport timeouts and 5xx outages are transient upstream failures.
		sentinel := ierr.ErrHTTPClient
		if status := int(tracker.lastStatus.Load()); status >= http.StatusBadRequest && status < http.StatusInternalServerError {
			sentinel = ierr.ErrValidation
		}
		return nil, ierr.NewError(reason).
			WithHint("Could not complete the workload identity federation exchange. Verify the workload identity pool, provider, and service account binding.").
			Mark(sentinel)
	}

	svc, err := servicecontrol.NewService(ctx, option.WithTokenSource(tokenSource))
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to build the GCP Service Control client").
			Mark(ierr.ErrSystem)
	}

	return svc, nil
}

func (c *client) Report(ctx context.Context, svc *servicecontrol.Service, in UsageReportInput) (*ReportResult, error) {
	metricValue := &servicecontrol.MetricValue{}
	switch in.ValueType {
	case types.GCPMetricValueTypeInt64:
		metricValue.Int64Value = &in.ValueCents
	case types.GCPMetricValueTypeDouble:
		valueCents := float64(in.ValueCents)
		metricValue.DoubleValue = &valueCents
	default:
		return nil, in.ValueType.Validate()
	}

	req := &servicecontrol.ReportRequest{
		Operations: []*servicecontrol.Operation{
			{
				OperationId:   in.OperationID,
				OperationName: "flexprice/usage_report",
				ConsumerId:    in.ConsumerID,
				StartTime:     in.StartTime.UTC().Format(time.RFC3339),
				EndTime:       in.EndTime.UTC().Format(time.RFC3339),
				MetricValueSets: []*servicecontrol.MetricValueSet{
					{
						MetricName:   in.MetricName,
						MetricValues: []*servicecontrol.MetricValue{metricValue},
					},
				},
			},
		},
	}

	resp, err := svc.Services.Report(in.ServiceName, req).Context(ctx).Do()
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("services.report call failed").
			Mark(ierr.ErrHTTPClient)
	}

	// HTTP 200 does not mean accepted — reportErrors must be inspected. Mirrors
	// awsmarketplace.Client.BatchMeterUsage's "a present Result is not the same as an accepted one."
	if len(resp.ReportErrors) == 0 {
		return &ReportResult{Accepted: true, OperationID: in.OperationID}, nil
	}

	result := &ReportResult{Accepted: false, OperationID: in.OperationID}
	if reportErr := resp.ReportErrors[0]; reportErr.Status != nil {
		result.ErrorCode = reportErr.Status.Code
		result.ErrorMessage = reportErr.Status.Message
	}
	return result, nil
}
