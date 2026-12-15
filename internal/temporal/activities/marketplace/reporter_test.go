package marketplace

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	mmtypes "github.com/aws/aws-sdk-go-v2/service/marketplacemetering/types"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration/awsmarketplace"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type fakeAWSClient struct {
	res *awsmarketplace.BatchMeterUsageResult
	err error
}

func (f fakeAWSClient) AssumeRole(context.Context, string, string, time.Duration) (aws.Credentials, error) {
	return aws.Credentials{}, nil
}

func (f fakeAWSClient) BatchMeterUsage(context.Context, aws.Credentials, string, awsmarketplace.UsageRecordInput) (*awsmarketplace.BatchMeterUsageResult, error) {
	return f.res, f.err
}

func TestReportAWSRecord_Outcomes(t *testing.T) {
	conn := &marketplaceConnection{
		conn: &connection.Connection{ID: "conn_1", ProviderType: types.SecretProviderAWSMarketplace},
		awsMappings: &awsConnectionMappings{
			licenseArnBySubscription: map[string]string{"sub_1": "arn:license"},
			awsAccountByCustomer:     map[string]string{"cust_1": "123"},
			plan:                     map[string]awsPlanMapping{"plan_1": {productCode: "prod", dimension: "usage_fee"}},
		},
	}
	rec := &usagerecord.UsageRecord{ID: "ur_1", SubscriptionID: "sub_1", CustomerID: "cust_1", PlanID: "plan_1",
		Amount: decimal.NewFromInt(1), Currency: "usd", PeriodEnd: time.Now().UTC()}

	tests := []struct {
		name       string
		client     fakeAWSClient
		wantOK     bool
		wantSkip   bool
		wantReason string
	}{
		{"accepted", fakeAWSClient{res: &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess, MeteringRecordID: "m1"}}, true, false, ""},
		{"invalid product code is permanent", fakeAWSClient{err: ierr.WithError(&mmtypes.InvalidProductCodeException{}).Mark(ierr.ErrHTTPClient)}, true, true, "InvalidProductCodeException"},
		{"timestamp out of bounds is permanent", fakeAWSClient{err: ierr.WithError(&mmtypes.TimestampOutOfBoundsException{}).Mark(ierr.ErrHTTPClient)}, true, true, "TimestampOutOfBoundsException"},
		{"duplicate record is permanent", fakeAWSClient{res: &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusDuplicateRecord}}, true, true, awsmarketplace.StatusDuplicateRecord},
		{"throttling retries", fakeAWSClient{err: ierr.WithError(&mmtypes.ThrottlingException{}).Mark(ierr.ErrHTTPClient)}, false, false, ""},
		{"customer not subscribed retries", fakeAWSClient{res: &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusCustomerNotSubscribed}}, false, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &MarketplaceReporter{awsClient: tt.client, logger: logger.NewNoopLogger()}
			entry, ok := r.reportAWSRecord(context.Background(), rec, conn)
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.wantSkip, entry.Skipped)
			require.Equal(t, tt.wantReason, entry.SkipReason)
		})
	}
}
