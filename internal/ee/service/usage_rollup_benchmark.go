package service

import (
	"context"
	"encoding/json"
	"math/rand/v2" // nosemgrep: go.lang.security.audit.crypto.math_random.math-random-used -- sampling, not security-sensitive
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/message/router/middleware"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/metrics"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
)

// UsageRollupBenchmarkService consumes sampled wallet balance reads of usage rollup tenants and computes each on
// both paths, so usage_rollup.shadow_reads{source="benchmark"} shows how often a served balance is wrong.
type UsageRollupBenchmarkService interface {
	RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration)
}

type usageRollupBenchmarkService struct {
	ServiceParams
}

func NewUsageRollupBenchmarkService(params ServiceParams) UsageRollupBenchmarkService {
	return &usageRollupBenchmarkService{ServiceParams: params}
}

// usageBenchmarkMessage is one sampled read on the usage benchmark topic.
type usageBenchmarkMessage struct {
	Source        types.UsageBenchmarkSource `json:"source"`
	TenantID      string                     `json:"tenant_id"`
	EnvironmentID string                     `json:"environment_id"`
	CustomerID    string                     `json:"customer_id"`
	WalletID      string                     `json:"wallet_id"`
	RequestedAt   time.Time                  `json:"requested_at"`
}

func (s *usageRollupBenchmarkService) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.UsageBenchmark.Enabled || s.UsageBenchmarkPubSub.PubSub == nil {
		s.Logger.Info(context.Background(), "usage benchmark handler disabled by configuration")
		return
	}
	throttle := middleware.NewThrottle(cfg.UsageBenchmark.RateLimit, time.Second)
	router.AddNoPublishHandler(
		"usage_benchmark_handler",
		cfg.UsageBenchmark.Topic,
		cfg.Kafka.TopicDLQ,
		s.UsageBenchmarkPubSub.PubSub,
		s.processMessage,
		throttle.Middleware,
	)
	s.Logger.Info(context.Background(), "registered usage benchmark handler",
		"topic", cfg.UsageBenchmark.Topic, "consumer_group", cfg.UsageBenchmark.ConsumerGroup)
}

// processMessage never returns an error: a sample that fails is counted as an error outcome, not retried.
func (s *usageRollupBenchmarkService) processMessage(ctx context.Context, msg *message.Message) error {
	var sample usageBenchmarkMessage
	if err := json.Unmarshal(msg.Payload, &sample); err != nil {
		s.Logger.Error(ctx, "invalid usage benchmark message", "error", err, "message_uuid", msg.UUID)
		return nil
	}
	if err := sample.Source.Validate(); err != nil {
		s.Logger.Error(ctx, "skipping usage benchmark message", "error", err, "message_uuid", msg.UUID)
		return nil
	}

	ctx = context.WithValue(ctx, types.CtxTenantID, sample.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, sample.EnvironmentID)
	wallets := &walletService{ServiceParams: s.ServiceParams}
	wallets.benchmarkUsageRollup(ctx, sample.WalletID)
	return nil
}

// sampleUsageRollupBenchmark publishes a share of an enabled tenant's wallet reads for the benchmark consumer. It
// never blocks or fails the read: the publish runs in the background and a failure is only logged.
func (s *walletService) sampleUsageRollupBenchmark(ctx context.Context, w *wallet.Wallet) {
	benchmark := s.Config.UsageBenchmark
	pubSub := s.UsageBenchmarkPubSub.PubSub
	if !benchmark.Enabled || pubSub == nil || !readsUsageRollup(ctx, s.Config) || rand.Float64() >= benchmark.SampleRate {
		return
	}

	sample := usageBenchmarkMessage{
		Source:        types.UsageBenchmarkSourceWalletBalance,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		CustomerID:    w.CustomerID,
		WalletID:      w.ID,
		RequestedAt:   clock.Now(),
	}
	payload, err := json.Marshal(sample)
	if err != nil {
		s.Logger.Error(ctx, "failed to encode usage benchmark sample", "error", err, "wallet_id", w.ID)
		return
	}
	msg := message.NewMessage(types.GenerateUUID(), payload)
	msg.Metadata.Set("tenant_id", sample.TenantID)
	msg.Metadata.Set("environment_id", sample.EnvironmentID)
	msg.Metadata.Set("partition_key", sample.CustomerID)

	publishCtx := context.WithoutCancel(ctx)
	go func() {
		if err := pubSub.Publish(publishCtx, benchmark.Topic, msg); err != nil {
			s.Logger.Error(publishCtx, "failed to publish usage benchmark sample", "error", err, "wallet_id", w.ID)
		}
	}()
}

// benchmarkUsageRollup computes a wallet's balance on the old path and compares the usage rollup balance with it.
func (s *walletService) benchmarkUsageRollup(ctx context.Context, walletID string) string {
	w, err := s.WalletRepo.GetWalletByID(ctx, walletID)
	if err != nil {
		s.Logger.Error(ctx, "usage benchmark: failed to load wallet", "error", err, "wallet_id", walletID)
		recordUsageRollupComparison(ctx, usageRollupShadowError, usageRollupComparisonBenchmark)
		return usageRollupShadowError
	}

	// Checked before the old path so an ineligible sample costs no ClickHouse reads.
	eligible, err := (&usageRollupService{ServiceParams: s.ServiceParams}).isEligible(ctx, w.CustomerID)
	if err != nil || !eligible {
		outcome := usageRollupShadowIneligible
		if err != nil {
			outcome = usageRollupShadowError
			s.Logger.Error(ctx, "usage benchmark: eligibility failed", "error", err, "wallet_id", w.ID)
		}
		recordUsageRollupComparison(ctx, outcome, usageRollupComparisonBenchmark)
		return outcome
	}

	old, err := s.computeRealtimeBalance(withUsageRollupPath(ctx, false), w)
	if err != nil {
		s.Logger.Error(ctx, "usage benchmark: old path balance failed", "error", err, "wallet_id", w.ID)
		recordUsageRollupComparison(ctx, usageRollupShadowError, usageRollupComparisonBenchmark)
		return usageRollupShadowError
	}
	return s.compareUsageRollupBalance(ctx, w, old, usageRollupComparisonBenchmark)
}

func recordUsageRollupComparison(ctx context.Context, outcome, source string) {
	metrics.RecordCounter(ctx, metrics.UsageRollupShadowReads, 1,
		metrics.L(metrics.KeyOutcome, outcome), metrics.L(metrics.KeySource, source))
}

// withinUsageRollupTolerance reports whether two balances differ by at most usageRollupBalanceTolerance of old.
func withinUsageRollupTolerance(old, rollup decimal.Decimal) bool {
	return rollup.Sub(old).Abs().LessThanOrEqual(old.Abs().Mul(usageRollupBalanceTolerance))
}

// usageRollupChargeDiff is one usage charge that differs between the two paths. A quantity difference points at
// the usage read (checkpoint rows, Redis hours or the ClickHouse gap); an amount-only one at pricing.
type usageRollupChargeDiff struct {
	SubscriptionID string `json:"subscription_id"`
	PriceID        string `json:"price_id"`
	MeterID        string `json:"meter_id"`
	PeriodStart    string `json:"period_start"`
	OldQuantity    string `json:"old_quantity"`
	RollupQuantity string `json:"rollup_quantity"`
	OldAmount      string `json:"old_amount"`
	RollupAmount   string `json:"rollup_amount"`
}

// logUsageRollupMismatch logs a balance that differs on the two paths with each usage charge that differs and the
// customer's checkpoint watermark, which splits checkpointed usage from usage read live.
func (s *walletService) logUsageRollupMismatch(ctx context.Context, w *wallet.Wallet, old, rollup decimal.Decimal, source string) {
	fields := []interface{}{
		"source", source,
		"wallet_id", w.ID,
		"customer_id", w.CustomerID,
		"served_balance", old.String(),
		"usage_rollup_balance", rollup.String(),
		"diff", rollup.Sub(old).String(),
	}

	diffs, err := s.usageRollupChargeDiffs(ctx, w)
	if err != nil {
		fields = append(fields, "charge_diffs_error", err.Error())
	} else {
		fields = append(fields, "charge_diffs", diffs)
	}

	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, []string{w.CustomerID})
	if err == nil && len(watermarks) > 0 {
		fields = append(fields, "checkpointed_until", watermarks[0].AggregatedUntil)
	}

	s.Logger.Info(ctx, "usage rollup shadow balance differs", fields...)
}

// usageRollupChargeDiffs prices each of w's subscriptions on both paths and returns the charges that differ.
func (s *walletService) usageRollupChargeDiffs(ctx context.Context, w *wallet.Wallet) ([]usageRollupChargeDiff, error) {
	subscriptions, err := s.balanceSubscriptions(ctx, w)
	if err != nil {
		return nil, err
	}

	var diffs []usageRollupChargeDiff
	for _, sub := range subscriptions {
		old, _, err := s.currentPeriodUsageCharges(withUsageRollupPath(ctx, false), sub)
		if err != nil {
			return nil, err
		}
		rollup, _, err := s.currentPeriodUsageCharges(withUsageRollupPath(ctx, true), sub)
		if err != nil {
			return nil, err
		}
		diffs = append(diffs, diffUsageCharges(sub.ID, old, rollup)...)
	}
	return diffs, nil
}

// diffUsageCharges pairs charges by price and period start; a charge only one path produced is reported with the
// other side empty.
func diffUsageCharges(subscriptionID string, old, rollup []dto.CreateInvoiceLineItemRequest) []usageRollupChargeDiff {
	chargeKey := func(c dto.CreateInvoiceLineItemRequest) string {
		return lo.FromPtr(c.PriceID) + "@" + lo.FromPtr(c.PeriodStart).UTC().Format(time.RFC3339)
	}
	rollupByKey := lo.KeyBy(rollup, chargeKey)

	var diffs []usageRollupChargeDiff
	for _, o := range old {
		diff := usageRollupChargeDiff{
			SubscriptionID: subscriptionID,
			PriceID:        lo.FromPtr(o.PriceID),
			MeterID:        lo.FromPtr(o.MeterID),
			PeriodStart:    lo.FromPtr(o.PeriodStart).UTC().Format(time.RFC3339),
			OldQuantity:    o.Quantity.String(),
			OldAmount:      o.Amount.String(),
		}
		r, found := rollupByKey[chargeKey(o)]
		delete(rollupByKey, chargeKey(o))
		if found && r.Quantity.Equal(o.Quantity) && r.Amount.Equal(o.Amount) {
			continue
		}
		if found {
			diff.RollupQuantity, diff.RollupAmount = r.Quantity.String(), r.Amount.String()
		}
		diffs = append(diffs, diff)
	}

	for _, r := range rollup {
		if _, unpaired := rollupByKey[chargeKey(r)]; !unpaired {
			continue
		}
		diffs = append(diffs, usageRollupChargeDiff{
			SubscriptionID: subscriptionID,
			PriceID:        lo.FromPtr(r.PriceID),
			MeterID:        lo.FromPtr(r.MeterID),
			PeriodStart:    lo.FromPtr(r.PeriodStart).UTC().Format(time.RFC3339),
			RollupQuantity: r.Quantity.String(),
			RollupAmount:   r.Amount.String(),
		})
	}
	return diffs
}
