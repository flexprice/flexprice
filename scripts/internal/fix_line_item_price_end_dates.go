package internal

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/flexprice/flexprice/ent"
	entsubscription "github.com/flexprice/flexprice/ent/subscription"
	"github.com/flexprice/flexprice/ent/subscriptionlineitem"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entRepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/tracing"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// unendedLineItemFinder finds the line items of a plan price that have no end date and sit on an
// active or trialing subscription of that plan.
type unendedLineItemFinder interface {
	Find(ctx context.Context, planID, priceID string, limit int) ([]*subscription.SubscriptionLineItem, error)
	// SubscriptionIDs pages live subscriptions in (afterID, endAt].
	SubscriptionIDs(ctx context.Context, planID, afterID, endAt string, limit int) ([]string, error)
	// CountBySubscriptions counts unended items per price.
	CountBySubscriptions(ctx context.Context, subscriptionIDs, priceIDs []string) (map[string]int, error)
}

type entUnendedLineItemFinder struct {
	client *ent.Client
}

func (f *entUnendedLineItemFinder) query(ctx context.Context, planID, priceID string) *ent.SubscriptionLineItemQuery {
	return f.client.SubscriptionLineItem.Query().
		Where(
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
			subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
			subscriptionlineitem.PriceID(priceID),
			subscriptionlineitem.Status(string(types.StatusPublished)),
			subscriptionlineitem.EndDateIsNil(),
			subscriptionlineitem.HasSubscriptionWith(
				entsubscription.PlanID(planID),
				entsubscription.Status(string(types.StatusPublished)),
				entsubscription.SubscriptionStatusIn(types.SubscriptionStatusActive, types.SubscriptionStatusTrialing),
			),
		)
}

func (f *entUnendedLineItemFinder) Find(ctx context.Context, planID, priceID string, limit int) ([]*subscription.SubscriptionLineItem, error) {
	items, err := f.query(ctx, planID, priceID).Limit(limit).All(ctx)
	if err != nil {
		return nil, err
	}
	return subscription.GetLineItemFromEntList(items), nil
}

func (f *entUnendedLineItemFinder) SubscriptionIDs(ctx context.Context, planID, afterID, endAt string, limit int) ([]string, error) {
	query := f.client.Subscription.Query().
		Where(
			entsubscription.TenantID(types.GetTenantID(ctx)),
			entsubscription.EnvironmentID(types.GetEnvironmentID(ctx)),
			entsubscription.PlanID(planID),
			entsubscription.Status(string(types.StatusPublished)),
			entsubscription.SubscriptionStatusIn(types.SubscriptionStatusActive, types.SubscriptionStatusTrialing),
			entsubscription.IDGT(afterID),
		)
	if endAt != "" {
		query = query.Where(entsubscription.IDLTE(endAt))
	}
	return query.
		Order(ent.Asc(entsubscription.FieldID)).
		Limit(limit).
		IDs(ctx)
}

func (f *entUnendedLineItemFinder) CountBySubscriptions(ctx context.Context, subscriptionIDs, priceIDs []string) (map[string]int, error) {
	var rows []struct {
		PriceID string `json:"price_id"`
		Count   int    `json:"count"`
	}
	err := f.client.SubscriptionLineItem.Query().
		Where(
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
			subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
			subscriptionlineitem.SubscriptionIDIn(subscriptionIDs...),
			subscriptionlineitem.PriceIDIn(priceIDs...),
			subscriptionlineitem.Status(string(types.StatusPublished)),
			subscriptionlineitem.EndDateIsNil(),
		).
		GroupBy(subscriptionlineitem.FieldPriceID).
		Aggregate(ent.Count()).
		Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(rows))
	for _, row := range rows {
		counts[row.PriceID] = row.Count
	}
	return counts, nil
}

type fixLineItemPriceEndDatesScript struct {
	planRepo     plan.Repository
	priceRepo    price.Repository
	lineItemRepo subscription.LineItemRepository
	finder       unendedLineItemFinder

	batchSize  int
	batchSleep time.Duration
	// Subscription id range, for sharding a dry run.
	startAfter string
	endAt      string
}

// pause throttles load between batches.
func (s *fixLineItemPriceEndDatesScript) pause() {
	if s.batchSleep > 0 {
		time.Sleep(s.batchSleep)
	}
}

// FixLineItemPriceEndDates sets the price's end date on plan line items of active and trialing
// subscriptions that have no end date. Line items that already have an end date are left alone.
func FixLineItemPriceEndDates() error {
	tenantID := os.Getenv("TENANT_ID")
	environmentID := os.Getenv("ENVIRONMENT_ID")
	userID := os.Getenv("USER_ID")
	// Writes only on APPLY=true, since scripts/main.go always sets DRY_RUN=false from its -dry-run default.
	// An explicit -dry-run=true still wins over APPLY=true.
	dryRun := os.Getenv("APPLY") != "true" || os.Getenv("DRY_RUN") == "true"
	outputFile := os.Getenv("OUTPUT_FILE")

	if tenantID == "" || environmentID == "" || userID == "" {
		return fmt.Errorf("TENANT_ID, ENVIRONMENT_ID and USER_ID are required")
	}
	if outputFile == "" {
		outputFile = fmt.Sprintf("line_item_price_end_dates_%s.csv", time.Now().UTC().Format("20060102_150405"))
	}

	log.Printf("Fixing line item price end dates for tenant: %s, environment: %s, dry_run: %v\n", // #nosec G706 -- operator tooling
		tenantID, environmentID, dryRun)

	script, err := newFixLineItemPriceEndDatesScript(dryRun)
	if err != nil {
		return fmt.Errorf("failed to initialize script: %w", err)
	}

	ctx := context.Background()
	ctx = context.WithValue(ctx, types.CtxTenantID, tenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, environmentID)
	ctx = context.WithValue(ctx, types.CtxUserID, userID)

	out, err := os.Create(outputFile) // #nosec G703,G304 -- operator-supplied report path
	if err != nil {
		return fmt.Errorf("failed to create output file: %w", err)
	}
	writer := csv.NewWriter(out)

	log.Printf("Report: %s\n", outputFile) // #nosec G706 -- operator tooling
	runErr := script.run(ctx, writer, userID, dryRun)
	writer.Flush()
	return errors.Join(runErr, writer.Error(), out.Close())
}

// run counts (dry run) or fixes the line items with no end date on every plan price that has one.
func (s *fixLineItemPriceEndDatesScript) run(ctx context.Context, writer *csv.Writer, userID string, dryRun bool) error {
	planFilter := types.NewNoLimitPlanFilter()
	planFilter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	plans, err := s.planRepo.ListAll(ctx, planFilter)
	if err != nil {
		return fmt.Errorf("failed to list plans: %w", err)
	}
	log.Printf("Found %d published plans\n", len(plans))

	header := []string{
		"plan_name", "plan_id", "price_id", "subscription_id", "line_item_id",
		"price_start_date", "price_end_date", "line_item_start_date", "line_item_end_date", "action",
	}
	if dryRun {
		header = []string{"plan_name", "plan_id", "price_id", "price_start_date", "price_end_date", "line_items_to_fix"}
	}
	if err := writer.Write(header); err != nil {
		return fmt.Errorf("failed to write report header: %w", err)
	}

	var total int
	for _, p := range plans {
		priceFilter := types.NewNoLimitPriceFilter().
			WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
			WithEntityIDs([]string{p.ID}).
			WithAllowExpiredPrices(true)
		prices, err := s.priceRepo.ListAll(ctx, priceFilter)
		if err != nil {
			return fmt.Errorf("failed to list prices of plan %s: %w", p.ID, err)
		}

		pricesWithEndDate := lo.Filter(prices, func(pr *price.Price, _ int) bool { return pr.EndDate != nil })
		if len(pricesWithEndDate) == 0 {
			continue
		}
		log.Printf("Plan %s: %d prices with an end date\n", p.ID, len(pricesWithEndDate)) // #nosec G706 -- operator tooling

		if dryRun {
			toFix, err := s.count(ctx, writer, p, pricesWithEndDate)
			total += toFix
			if err != nil {
				return err
			}
			continue
		}

		for _, endingPrice := range pricesWithEndDate {
			fixed, err := s.fix(ctx, writer, p, endingPrice, userID)
			total += fixed
			if err != nil {
				return err
			}
			log.Printf("Price %s: %d line items fixed\n", endingPrice.ID, fixed) // #nosec G706 -- operator tooling
		}
	}

	log.Printf("Done. line items fixed (or to fix in a dry run): %d\n", total)
	return nil
}

// count batches subscriptions, tallying unended items.
func (s *fixLineItemPriceEndDatesScript) count(ctx context.Context, writer *csv.Writer, p *plan.Plan, pricesWithEndDate []*price.Price) (int, error) {
	priceIDs := lo.Map(pricesWithEndDate, func(pr *price.Price, _ int) string { return pr.ID })
	toFix := make(map[string]int)
	var runningTotal int
	afterID := s.startAfter
	for checked := 0; ; {
		subIDs, err := s.finder.SubscriptionIDs(ctx, p.ID, afterID, s.endAt, s.batchSize)
		if err != nil {
			return 0, fmt.Errorf("failed to list subscriptions of plan %s: %w", p.ID, err)
		}
		if len(subIDs) == 0 {
			break
		}
		counts, err := s.finder.CountBySubscriptions(ctx, subIDs, priceIDs)
		if err != nil {
			return 0, fmt.Errorf("failed to count line items of plan %s: %w", p.ID, err)
		}
		for priceID, n := range counts {
			toFix[priceID] += n
			runningTotal += n
		}
		checked += len(subIDs)
		afterID = subIDs[len(subIDs)-1]
		log.Printf("Plan %s: %d subscriptions checked, %d line items to fix so far, last %s\n", p.ID, checked, runningTotal, afterID) // #nosec G706 -- operator tooling
		s.pause()
	}

	var total int
	for _, endingPrice := range pricesWithEndDate {
		n := toFix[endingPrice.ID]
		if n == 0 {
			continue
		}
		total += n
		if err := writer.Write([]string{
			p.Name,
			p.ID,
			endingPrice.ID,
			formatOptionalTime(lo.FromPtr(endingPrice.StartDate)),
			endingPrice.EndDate.Format(time.RFC3339),
			strconv.Itoa(n),
		}); err != nil {
			return total, fmt.Errorf("failed to write report row: %w", err)
		}
	}
	return total, nil
}

// fix sets the price's end date on its line items a batch at a time. Fixed line items no longer match
// the query, so each batch is read from the start and the loop ends when none are left.
func (s *fixLineItemPriceEndDatesScript) fix(ctx context.Context, writer *csv.Writer, p *plan.Plan, endingPrice *price.Price, userID string) (int, error) {
	var fixed int
	for {
		items, err := s.finder.Find(ctx, p.ID, endingPrice.ID, s.batchSize)
		if err != nil {
			return fixed, fmt.Errorf("failed to list line items of price %s: %w", endingPrice.ID, err)
		}
		if len(items) == 0 {
			return fixed, nil
		}

		var failed int
		for _, item := range items {
			lineItemEndDate := *endingPrice.EndDate
			// Same clamp as plan price sync: a price that ended before the line started ends it at its start
			if lineItemEndDate.Before(item.StartDate) {
				lineItemEndDate = item.StartDate
			}

			baseModel := item.BaseModel
			baseModel.UpdatedBy = userID
			updatedItem := subscription.NewSubscriptionLineItemBuilder(item).
				WithEndDate(lineItemEndDate).
				WithBaseModel(baseModel).
				Build()
			action := "updated"
			if err := s.lineItemRepo.Update(ctx, updatedItem); err != nil {
				log.Printf("Failed to update line item %s: %v\n", item.ID, err) // #nosec G706 -- operator tooling
				action = "failed"
				failed++
			} else {
				fixed++
			}

			if err := writer.Write([]string{
				p.Name,
				p.ID,
				endingPrice.ID,
				item.SubscriptionID,
				item.ID,
				formatOptionalTime(lo.FromPtr(endingPrice.StartDate)),
				endingPrice.EndDate.Format(time.RFC3339),
				item.StartDate.Format(time.RFC3339),
				lineItemEndDate.Format(time.RFC3339),
				action,
			}); err != nil {
				return fixed, fmt.Errorf("failed to write report row: %w", err)
			}
		}

		// A failed line item still matches the query, so stop here and let a rerun pick it up
		if failed > 0 {
			return fixed, fmt.Errorf("%d line items of price %s failed to update", failed, endingPrice.ID)
		}
		s.pause()
	}
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func newFixLineItemPriceEndDatesScript(dryRun bool) (*fixLineItemPriceEndDatesScript, error) {
	batchSize := 1000
	if v := os.Getenv("BATCH_SIZE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("BATCH_SIZE must be a positive integer, got %q", v)
		}
		batchSize = n
	}
	var batchSleep time.Duration
	if v := os.Getenv("BATCH_SLEEP"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("BATCH_SLEEP must be a non-negative duration like 2s, got %q", v)
		}
		batchSleep = d
	}
	startAfter, endAt := os.Getenv("START_AFTER"), os.Getenv("END_AT")
	if (startAfter != "" || endAt != "") && !dryRun {
		return nil, fmt.Errorf("START_AFTER and END_AT only apply to a dry run")
	}

	cfg, err := config.NewConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	logr, err := logger.NewLogger(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create logger: %w", err)
	}

	entClient, err := postgres.NewEntClients(cfg, logr)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to postgres: %w", err)
	}
	client := postgres.NewClient(entClient, logr, tracing.NewService(cfg, logr))
	redisCache := cache.NewRedisCache()

	// Applying reads its own updates back, which a lagging replica would not show yet
	finderClient := entClient.Writer
	if dryRun {
		finderClient = entClient.Reader
	}

	return &fixLineItemPriceEndDatesScript{
		planRepo:     entRepo.NewPlanRepository(client, logr, cache.NewInMemoryCache()),
		priceRepo:    entRepo.NewPriceRepository(client, logr, redisCache),
		lineItemRepo: entRepo.NewSubscriptionLineItemRepository(client, logr),
		finder:       &entUnendedLineItemFinder{client: finderClient},
		batchSize:    batchSize,
		batchSleep:   batchSleep,
		startAfter:   startAfter,
		endAt:        endAt,
	}, nil
}
