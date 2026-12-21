package marketplace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

const marketplaceAuthFailureWindow = 3 * time.Hour

func usageRecordSnapshot(rec *usagerecord.UsageRecord) *webhookDto.MarketplaceUsageRecord {
	return &webhookDto.MarketplaceUsageRecord{
		ID:                 rec.ID,
		CustomerID:         rec.CustomerID,
		CustomerExternalID: rec.CustomerExternalID,
		SubscriptionID:     rec.SubscriptionID,
		PlanID:             rec.PlanID,
		Amount:             rec.Amount,
		Currency:           rec.Currency,
		PeriodStart:        rec.PeriodStart.UTC(),
		PeriodEnd:          rec.PeriodEnd.UTC(),
		Synced:             rec.Synced,
		Syncs:              rec.Syncs,
	}
}

// publishConnectionAuthFailed tells the tenant their connection could not authenticate, so nothing
// on it can be reported until it is fixed. Only actual tenant credential rejections (ErrValidation)
// fire this event; platform failures (ErrSystem) and transient transport/5xx errors (ErrHTTPClient)
// are logged only.
func (r *MarketplaceReporter) publishConnectionAuthFailed(ctx context.Context, conn *connection.Connection, err error) {
	if !ierr.IsValidation(err) {
		return
	}

	failure := webhookDto.NewMarketplaceError(types.MarketplaceFailureReasonAuthFailed, "")
	window := failure.OccurredAt.UTC().Truncate(marketplaceAuthFailureWindow).Format(time.RFC3339)
	eventID := marketplaceWebhookEventID(string(types.WebhookEventMarketplaceConnectionAuthFailed),
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), conn.ID, window)

	// The event is about the connection, which is not a webhook entity type, so none is set.
	_ = r.marketplaceService.PublishWebhook(ctx, types.WebhookEventMarketplaceConnectionAuthFailed, "", "", &webhookDto.InternalMarketplaceEvent{
		Marketplace:  conn.ProviderType,
		ConnectionID: conn.ID,
		Error:        failure,
	}, eventID)
}

// publishUsageReportOutcome tells the tenant whether one marketplace accepted rec during the
// reporting cron. On success, rec.Syncs carries the marketplace's reporting id; on failure,
// failure says why.
func (r *MarketplaceReporter) publishUsageReportOutcome(
	ctx context.Context,
	eventName types.WebhookEventName,
	rec *usagerecord.UsageRecord,
	marketplaceConn *marketplaceConnection,
	failure *webhookDto.MarketplaceError,
) {
	agreementID := marketplaceConn.agreementIDFor(rec.SubscriptionID)
	eventID := ""
	if failure != nil {
		eventID = marketplaceWebhookEventID(string(eventName), types.GetTenantID(ctx), types.GetEnvironmentID(ctx),
			rec.ID, string(marketplaceConn.conn.ProviderType), marketplaceConn.conn.ID, agreementID, string(failure.Reason))
	}
	_ = r.marketplaceService.PublishWebhook(ctx, eventName, types.SystemEntityTypeSubscription, rec.SubscriptionID, &webhookDto.InternalMarketplaceEvent{
		Marketplace:    marketplaceConn.conn.ProviderType,
		ConnectionID:   marketplaceConn.conn.ID,
		SubscriptionID: rec.SubscriptionID,
		AgreementID:    agreementID,
		UsageRecord:    usageRecordSnapshot(rec),
		Error:          failure,
	}, eventID)
}

func marketplaceWebhookEventID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return types.UUID_PREFIX_SYSTEM_EVENT + "_" + hex.EncodeToString(sum[:16])
}
