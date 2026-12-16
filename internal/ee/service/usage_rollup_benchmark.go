package service

import (
	"context"
	"encoding/json"
	"math/rand/v2" // nosemgrep: go.lang.security.audit.crypto.math_random.math-random-used -- sampling, not security-sensitive
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/message/router/middleware"
	"github.com/samber/lo"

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

// usageBenchmarkSource names what a usage benchmark message samples; the consumer routes on it.
type usageBenchmarkSource string

// usageBenchmarkSourceWalletBalance is a wallet balance read of a tenant served from the usage rollup.
const usageBenchmarkSourceWalletBalance usageBenchmarkSource = "wallet_balance"

// usageBenchmarkMessage is one sampled read on the usage benchmark topic.
type usageBenchmarkMessage struct {
	Source        usageBenchmarkSource `json:"source"`
	TenantID      string               `json:"tenant_id"`
	EnvironmentID string               `json:"environment_id"`
	CustomerID    string               `json:"customer_id"`
	WalletID      string               `json:"wallet_id"`
	RequestedAt   time.Time            `json:"requested_at"`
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
	if sample.Source != usageBenchmarkSourceWalletBalance {
		s.Logger.Info(ctx, "skipping usage benchmark message with unknown source", "source", sample.Source, "message_uuid", msg.UUID)
		return nil
	}

	ctx = context.WithValue(ctx, types.CtxTenantID, sample.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, sample.EnvironmentID)
	wallets := NewWalletService(s.ServiceParams).(*walletService)
	wallets.benchmarkUsageRollup(ctx, sample.WalletID, sample.RequestedAt)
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
		Source:        usageBenchmarkSourceWalletBalance,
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
func (s *walletService) benchmarkUsageRollup(ctx context.Context, walletID string, requestedAt time.Time) string {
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
	return s.compareUsageRollupBalance(ctx, w, old, usageRollupComparisonBenchmark, requestedAt)
}

func recordUsageRollupComparison(ctx context.Context, outcome, source string) {
	metrics.RecordCounter(ctx, metrics.UsageRollupShadowReads, 1,
		metrics.L(metrics.KeyOutcome, outcome), metrics.L(metrics.KeySource, source))
}

// logUsageRollupMismatch logs both balance responses of a read whose balances differ. Usage that differs points at
// the usage read, an unpaid amount that differs at the invoice read; checkpointed_until splits checkpointed usage from
// usage read live.
func (s *walletService) logUsageRollupMismatch(
	ctx context.Context,
	w *wallet.Wallet,
	old, rollup *dto.WalletBalanceResponse,
	source string,
	requestedAt time.Time,
) {
	fields := []interface{}{
		"source", source,
		"wallet_id", w.ID,
		"customer_id", w.CustomerID,
		"requested_at", requestedAt,
		"served_balance", lo.FromPtr(old.RealTimeBalance).String(),
		"usage_rollup_balance", lo.FromPtr(rollup.RealTimeBalance).String(),
		"diff", lo.FromPtr(rollup.RealTimeBalance).Sub(lo.FromPtr(old.RealTimeBalance)).String(),
		"served_current_period_usage", lo.FromPtr(old.CurrentPeriodUsage).String(),
		"usage_rollup_current_period_usage", lo.FromPtr(rollup.CurrentPeriodUsage).String(),
		"served_unpaid_invoices_amount", lo.FromPtr(old.UnpaidInvoicesAmount).String(),
		"usage_rollup_unpaid_invoices_amount", lo.FromPtr(rollup.UnpaidInvoicesAmount).String(),
	}
	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, []string{w.CustomerID})
	if err == nil && len(watermarks) > 0 {
		fields = append(fields, "checkpointed_until", watermarks[0].AggregatedUntil)
	}
	//loglint:warn-ok deployments that log at warn must still show each differing balance
	s.Logger.Warn(ctx, "usage rollup shadow balance differs", fields...)
}
