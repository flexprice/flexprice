package ent

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/meterusagecheckpoint"
	"github.com/flexprice/flexprice/ent/meterusagecheckpointwatermark"
	"github.com/flexprice/flexprice/ent/meterusagedailyrollup"
	domainCheckpoint "github.com/flexprice/flexprice/internal/domain/meterusagecheckpoint"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
)

type meterUsageCheckpointRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewMeterUsageCheckpointRepository(client postgres.IClient, log *logger.Logger) domainCheckpoint.Repository {
	return &meterUsageCheckpointRepository{client: client, log: log}
}

func (r *meterUsageCheckpointRepository) GetLatestBefore(
	ctx context.Context,
	params domainCheckpoint.GetLatestBeforeParams,
) (*domainCheckpoint.MeterUsageCheckpoint, error) {
	span := StartRepositorySpan(ctx, "meter_usage_checkpoint", "get_latest_before", map[string]interface{}{
		"customer_id":      params.CustomerID,
		"meter_id":         params.MeterID,
		"aggregation_type": params.AggregationType,
	})
	defer FinishSpan(span)

	row, err := r.client.Writer(ctx).MeterUsageCheckpoint.Query().
		Where(
			meterusagecheckpoint.TenantID(types.GetTenantID(ctx)),
			meterusagecheckpoint.EnvironmentID(types.GetEnvironmentID(ctx)),
			meterusagecheckpoint.CustomerID(params.CustomerID),
			meterusagecheckpoint.MeterID(params.MeterID),
			meterusagecheckpoint.AggregationType(params.AggregationType),
			meterusagecheckpoint.AggregatedUntilLT(params.Before),
			meterusagecheckpoint.PeriodStartIsNil(),
			meterusagecheckpoint.Status(string(types.StatusPublished)),
		).
		Order(ent.Desc(meterusagecheckpoint.FieldAggregatedUntil)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to look up meter usage checkpoint").
			Mark(ierr.ErrDatabase)
	}
	return domainCheckpoint.FromEnt(row), nil
}

func (r *meterUsageCheckpointRepository) Upsert(
	ctx context.Context,
	c *domainCheckpoint.MeterUsageCheckpoint,
) (*domainCheckpoint.MeterUsageCheckpoint, error) {
	if c == nil || c.ID == "" || c.CustomerID == "" || c.MeterID == "" || c.AggregatedUntil.IsZero() || !c.AggregationType.Validate() {
		return nil, ierr.NewError("invalid meter usage checkpoint").Mark(ierr.ErrValidation)
	}
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	if tenantID == "" || c.TenantID != tenantID || (c.EnvironmentID != "" && c.EnvironmentID != environmentID) {
		return nil, ierr.NewError("checkpoint scope does not match request context").Mark(ierr.ErrValidation)
	}
	checkpoint := *c
	checkpoint.EnvironmentID = environmentID
	span := StartRepositorySpan(ctx, "meter_usage_checkpoint", "upsert", map[string]interface{}{
		"customer_id": c.CustomerID, "meter_id": c.MeterID, "aggregated_until": c.AggregatedUntil,
	})
	defer FinishSpan(span)
	var saved *domainCheckpoint.MeterUsageCheckpoint
	err := r.client.WithTx(ctx, func(txCtx context.Context) error {
		key := fmt.Sprintf("meter_usage_checkpoint:%s:%s:%s:%s", tenantID, environmentID, c.CustomerID, c.MeterID)
		if err := r.client.LockWithWait(txCtx, postgres.LockRequest{Key: key}); err != nil {
			return err
		}
		existing, err := r.updateExisting(txCtx, &checkpoint)
		if err != nil {
			return err
		}
		if existing != nil {
			saved = existing
			return nil
		}
		created, err := r.client.Writer(txCtx).MeterUsageCheckpoint.Create().
			SetID(checkpoint.ID).
			SetCustomerID(checkpoint.CustomerID).
			SetMeterID(checkpoint.MeterID).
			SetAggregationType(checkpoint.AggregationType).
			SetTotal(checkpoint.Total).
			SetAggregatedUntil(checkpoint.AggregatedUntil).
			SetNillableInvoiceID(checkpoint.InvoiceID).
			SetTenantID(tenantID).
			SetEnvironmentID(environmentID).
			SetStatus(string(types.StatusPublished)).
			SetCreatedAt(checkpoint.CreatedAt).
			SetUpdatedAt(checkpoint.UpdatedAt).
			SetCreatedBy(checkpoint.CreatedBy).
			SetUpdatedBy(checkpoint.UpdatedBy).
			Save(txCtx)
		if err != nil {
			return err
		}
		saved = domainCheckpoint.FromEnt(created)
		return nil
	})
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to save meter usage checkpoint").Mark(ierr.ErrDatabase)
	}
	return saved, nil
}

func (r *meterUsageCheckpointRepository) DeleteAfter(ctx context.Context, params domainCheckpoint.DeleteAfterParams) error {
	if len(params.CustomerIDs) == 0 {
		return nil
	}

	span := StartRepositorySpan(ctx, "meter_usage_checkpoint", "delete_after", map[string]interface{}{
		"customer_count": len(params.CustomerIDs),
		"meter_count":    len(params.MeterIDs),
	})
	defer FinishSpan(span)

	query := r.client.Writer(ctx).MeterUsageCheckpoint.Delete().
		Where(
			meterusagecheckpoint.TenantID(types.GetTenantID(ctx)),
			meterusagecheckpoint.EnvironmentID(types.GetEnvironmentID(ctx)),
			meterusagecheckpoint.CustomerIDIn(params.CustomerIDs...),
			meterusagecheckpoint.AggregatedUntilGT(params.After),
			meterusagecheckpoint.PeriodStartIsNil(),
		)
	if len(params.MeterIDs) > 0 {
		query = query.Where(meterusagecheckpoint.MeterIDIn(params.MeterIDs...))
	}

	if _, err := query.Exec(ctx); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to delete meter usage checkpoints").
			Mark(ierr.ErrDatabase)
	}
	return nil
}

// updateExisting sets the total on the checkpoint with the same key, returning nil
// when there is none yet.
func (r *meterUsageCheckpointRepository) updateExisting(
	ctx context.Context,
	c *domainCheckpoint.MeterUsageCheckpoint,
) (*domainCheckpoint.MeterUsageCheckpoint, error) {
	client := r.client.Writer(ctx)
	existing, err := client.MeterUsageCheckpoint.Query().
		Where(
			meterusagecheckpoint.TenantID(types.GetTenantID(ctx)),
			meterusagecheckpoint.EnvironmentID(c.EnvironmentID),
			meterusagecheckpoint.CustomerID(c.CustomerID),
			meterusagecheckpoint.MeterID(c.MeterID),
			meterusagecheckpoint.AggregatedUntil(c.AggregatedUntil),
			meterusagecheckpoint.PeriodStartIsNil(),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to look up meter usage checkpoint").
			Mark(ierr.ErrDatabase)
	}

	updated, err := client.MeterUsageCheckpoint.UpdateOneID(existing.ID).
		Where(meterusagecheckpoint.TenantID(types.GetTenantID(ctx)), meterusagecheckpoint.EnvironmentID(types.GetEnvironmentID(ctx))).
		SetAggregationType(c.AggregationType).
		SetTotal(c.Total).
		SetNillableInvoiceID(c.InvoiceID).
		SetStatus(string(types.StatusPublished)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		Save(ctx)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to update meter usage checkpoint").
			Mark(ierr.ErrDatabase)
	}
	return domainCheckpoint.FromEnt(updated), nil
}

func (r *meterUsageCheckpointRepository) ListDailyTotals(
	ctx context.Context,
	customerID string,
	from, to time.Time,
) ([]domainCheckpoint.DailyTotal, error) {
	span := StartRepositorySpan(ctx, "meter_usage_checkpoint", "list_daily_totals", map[string]interface{}{
		"customer_id": customerID, "from": from, "to": to,
	})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).MeterUsageDailyRollup.Query().
		Where(
			meterusagedailyrollup.TenantID(types.GetTenantID(ctx)),
			meterusagedailyrollup.EnvironmentID(types.GetEnvironmentID(ctx)),
			meterusagedailyrollup.CustomerID(customerID),
			meterusagedailyrollup.StartTimeLT(to),
			meterusagedailyrollup.EndTimeGT(from),
			meterusagedailyrollup.Status(string(types.StatusPublished)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list daily usage totals").Mark(ierr.ErrDatabase)
	}
	return lo.Map(rows, func(row *ent.MeterUsageDailyRollup, _ int) domainCheckpoint.DailyTotal {
		return domainCheckpoint.DailyTotal{
			MeterID: row.MeterID, AggregationType: row.AggregationType,
			StartTime: row.StartTime.UTC(), EndTime: row.EndTime.UTC(), Quantity: row.Total,
		}
	}), nil
}

func (r *meterUsageCheckpointRepository) ListMeterUsageCheckpointWatermarks(
	ctx context.Context,
	customerIDs []string,
) ([]*domainCheckpoint.MeterUsageCheckpointWatermark, error) {
	if len(customerIDs) == 0 {
		return nil, nil
	}
	span := StartRepositorySpan(ctx, "meter_usage_checkpoint", "list_meter_usage_checkpoint_watermarks", map[string]interface{}{
		"customers": len(customerIDs),
	})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).MeterUsageCheckpointWatermark.Query().
		Where(
			meterusagecheckpointwatermark.TenantID(types.GetTenantID(ctx)),
			meterusagecheckpointwatermark.EnvironmentID(types.GetEnvironmentID(ctx)),
			meterusagecheckpointwatermark.CustomerIDIn(customerIDs...),
			meterusagecheckpointwatermark.Status(string(types.StatusPublished)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list meter usage checkpoint watermarks").Mark(ierr.ErrDatabase)
	}
	return lo.Map(rows, func(row *ent.MeterUsageCheckpointWatermark, _ int) *domainCheckpoint.MeterUsageCheckpointWatermark {
		return &domainCheckpoint.MeterUsageCheckpointWatermark{CustomerID: row.CustomerID, AggregatedUntil: row.AggregatedUntil}
	}), nil
}

// Lists up to $6 eligible customers with an active or trialing subscription and no published watermark,
// newest first (ULID order), using idx_customers_usage_rollup_eligible backward,
// meterusagecheckpointwatermark_customer for the anti-join, and
// subscription_tenant_id_environment_id_customer_id_status for the subscription check.
const listUncheckpointedCustomerExternalIDsSQL = `
SELECT c.external_id
FROM customers c
WHERE c.tenant_id = $1
  AND c.environment_id = $2
  AND c.status = $3
  AND c.usage_rollup_eligible = true
  AND EXISTS (
    SELECT 1
    FROM subscriptions s
    WHERE s.tenant_id = c.tenant_id
      AND s.environment_id = c.environment_id
      AND s.customer_id = c.id
      AND s.status = $3
      AND s.subscription_status IN ($4, $5)
  )
  AND NOT EXISTS (
    SELECT 1
    FROM meter_usage_checkpoint_watermarks w
    WHERE w.tenant_id = c.tenant_id
      AND w.environment_id = c.environment_id
      AND w.customer_id = c.id
      AND w.status = $3
  )
ORDER BY c.id DESC
LIMIT $6`

func (r *meterUsageCheckpointRepository) ListUncheckpointedCustomerExternalIDs(
	ctx context.Context,
	limit int,
) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	if tenantID == "" || environmentID == "" {
		return nil, ierr.NewError("tenant and environment are required").Mark(ierr.ErrValidation)
	}
	span := StartRepositorySpan(ctx, "meter_usage_checkpoint", "list_uncheckpointed_customer_external_ids", map[string]interface{}{
		"limit": limit,
	})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, listUncheckpointedCustomerExternalIDsSQL,
		tenantID, environmentID, string(types.StatusPublished),
		string(types.SubscriptionStatusActive), string(types.SubscriptionStatusTrialing), limit)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to list uncheckpointed customers").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var externalIDs []string
	for rows.Next() {
		var externalID string
		if err := rows.Scan(&externalID); err != nil {
			SetSpanError(span, err)
			return nil, ierr.WithError(err).WithHint("Failed to read uncheckpointed customer external ID").Mark(ierr.ErrDatabase)
		}
		externalIDs = append(externalIDs, externalID)
	}
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to iterate uncheckpointed customers").Mark(ierr.ErrDatabase)
	}
	return externalIDs, nil
}

// Upserts each customer's watermark to its To. An existing watermark moves only while it is still at the
// From the run read (NULL for a customer that had none), so a retried run never adds usage twice.
const upsertWatermarksSQL = `
WITH v AS (
	SELECT * FROM unnest($6::text[], $7::text[], $8::text[], $9::timestamptz[]) AS v(id, customer_id, from_ts, to_ts)
)
INSERT INTO meter_usage_checkpoint_watermarks AS w
	(id, tenant_id, environment_id, status, created_at, updated_at, created_by, updated_by, customer_id, aggregated_until)
SELECT v.id, $1, $2, $3, $4, $4, NULLIF($5, ''), NULLIF($5, ''), v.customer_id, v.to_ts FROM v
ON CONFLICT (tenant_id, environment_id, customer_id) DO UPDATE
SET aggregated_until = EXCLUDED.aggregated_until, updated_at = EXCLUDED.updated_at, updated_by = EXCLUDED.updated_by
WHERE w.aggregated_until = (SELECT NULLIF(v.from_ts, '')::timestamptz FROM v WHERE v.customer_id = EXCLUDED.customer_id)
RETURNING w.customer_id`

// Adds each meter's quantity to its daily total: MAX keeps the higher value, SUM and COUNT add.
const addDailyTotalsSQL = `
INSERT INTO meter_usage_daily_rollup
	(id, tenant_id, environment_id, status, created_at, updated_at, created_by, updated_by,
	 customer_id, meter_id, aggregation_type, start_time, end_time, total)
SELECT v.id, $1, $2, $3, $4, $4, NULLIF($5, ''), NULLIF($5, ''),
	v.customer_id, v.meter_id, v.aggregation_type, v.start_time, v.end_time, v.quantity
FROM unnest($6::text[], $7::text[], $8::text[], $9::text[], $10::timestamptz[], $11::timestamptz[], $12::numeric[])
	AS v(id, customer_id, meter_id, aggregation_type, start_time, end_time, quantity)
ON CONFLICT (tenant_id, environment_id, customer_id, meter_id, start_time)
DO UPDATE SET
	total = CASE WHEN meter_usage_daily_rollup.aggregation_type = $13
		THEN GREATEST(meter_usage_daily_rollup.total, EXCLUDED.total)
		ELSE meter_usage_daily_rollup.total + EXCLUDED.total END,
	updated_at = EXCLUDED.updated_at,
	updated_by = EXCLUDED.updated_by`

func (r *meterUsageCheckpointRepository) UpdateCustomerCheckpoints(
	ctx context.Context,
	updates []*domainCheckpoint.CustomerCheckpointUpdate,
) (int, error) {
	if len(updates) == 0 {
		return 0, nil
	}
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	if tenantID == "" || environmentID == "" {
		return 0, ierr.NewError("tenant and environment are required").Mark(ierr.ErrValidation)
	}
	span := StartRepositorySpan(ctx, "meter_usage_checkpoint", "update_customer_checkpoints", map[string]interface{}{
		"customers": len(updates),
	})
	defer FinishSpan(span)

	now, userID, published := clock.Now(), types.GetUserID(ctx), string(types.StatusPublished)
	var ids, customers, froms, tos []string
	for _, u := range updates {
		ids = append(ids, types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER_USAGE_CHECKPOINT_WATERMARK))
		customers = append(customers, u.CustomerID)
		froms = append(froms, formatOptionalTimestamp(u.From))
		tos = append(tos, formatTimestamp(u.To))
	}

	applied := make(map[string]bool, len(updates))
	err := r.client.WithTx(ctx, func(txCtx context.Context) error {
		db := r.client.Writer(txCtx)
		rows, err := db.QueryContext(txCtx, upsertWatermarksSQL, tenantID, environmentID, published, now, userID,
			pq.Array(ids), pq.Array(customers), pq.Array(froms), pq.Array(tos))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var customerID string
			if err := rows.Scan(&customerID); err != nil {
				return err
			}
			applied[customerID] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// The watermark rows stay locked until commit, so the job cannot add to these rows in between.
		var totalIDs, totalCustomers, meters, aggregations, startTimes, endTimes, quantities []string
		for _, u := range updates {
			if !applied[u.CustomerID] {
				continue
			}
			for _, t := range u.Totals {
				totalIDs = append(totalIDs, types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER_USAGE_DAILY_ROLLUP))
				totalCustomers = append(totalCustomers, u.CustomerID)
				meters = append(meters, t.MeterID)
				aggregations = append(aggregations, string(t.AggregationType))
				startTimes = append(startTimes, formatTimestamp(t.StartTime))
				endTimes = append(endTimes, formatTimestamp(t.EndTime))
				quantities = append(quantities, t.Quantity.String())
			}
		}
		if len(totalIDs) == 0 {
			return nil
		}
		_, err = db.ExecContext(txCtx, addDailyTotalsSQL, tenantID, environmentID, published, now, userID,
			pq.Array(totalIDs), pq.Array(totalCustomers), pq.Array(meters), pq.Array(aggregations),
			pq.Array(startTimes), pq.Array(endTimes), pq.Array(quantities), string(types.AggregationMax))
		return err
	})
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).WithHint("Failed to update customer usage checkpoints").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return len(applied), nil
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// formatOptionalTimestamp is formatTimestamp, or "" (NULL in the SQL above) for the zero time.
func formatOptionalTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return formatTimestamp(t)
}
