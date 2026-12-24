package service

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

func (s *subscriptionModificationService) executeMarkupModification(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyMarkupParams,
) (*dto.SubscriptionModifyResponse, error) {
	sp := s.serviceParams
	var changed []dto.ChangedLineItem
	var schedule *subscription.SubscriptionSchedule
	err := sp.DB.WithTx(ctx, func(ctx context.Context) error {
		sub, err := sp.SubRepo.GetForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		effective, err := s.markupChangeTime(ctx, sub, params)
		if err != nil {
			return err
		}
		if params.ChangeAt != nil && *params.ChangeAt == types.ScheduleTypePeriodEnd {
			if _, _, _, err := s.resolveMarkupChange(ctx, subscriptionID, params, effective); err != nil {
				return err
			}
			schedule = subscription.NewPendingScheduleBuilder(ctx, sub, types.SubscriptionScheduleChangeTypeMarkupChange, effective).Build()
			schedule.Configuration, err = json.Marshal(params)
			if err != nil {
				return err
			}
			return sp.SubScheduleRepo.Create(ctx, schedule)
		}
		changed, _, err = s.applyMarkupChange(ctx, subscriptionID, params, effective)
		return err
	})
	if err != nil {
		return nil, err
	}
	if schedule == nil {
		s.notifyMarkupChanged(ctx, subscriptionID, params, len(changed)/2)
	}
	subResp, err := s.subscriptionService.GetSubscription(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	resp := &dto.SubscriptionModifyResponse{Subscription: subResp, ChangedResources: dto.ChangedResources{LineItems: changed}}
	if schedule != nil {
		resp.IsScheduled = true
		resp.ScheduleID = &schedule.ID
		resp.ScheduledAt = &schedule.ScheduledAt
	}
	return resp, nil
}

func (s *subscriptionModificationService) notifyMarkupChanged(ctx context.Context, id string, params *dto.SubModifyMarkupParams, moved int) {
	sp := s.serviceParams
	sp.Logger.Info(ctx, "changed subscription markup", "subscription_id", id, "action", params.Action, "line_items_moved", moved)
	NotifySubscriptionChanged(ctx, sp, id)
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, id)
}

// applyMarkupChange resolves current prices under the subscription lock for both immediate and scheduled edits.
func (s *subscriptionModificationService) applyMarkupChange(ctx context.Context, id string, params *dto.SubModifyMarkupParams, effective time.Time) ([]dto.ChangedLineItem, *subscription.Subscription, error) {
	sp := s.serviceParams
	lineItems, sources, sub, err := s.resolveMarkupChange(ctx, id, params, effective)
	if err != nil {
		return nil, nil, err
	}
	var changed []dto.ChangedLineItem
	sub = subscription.NewSubscriptionBuilder(sub).WithMarkupPercent(params.MarkupPercent).Build()
	if err := sp.SubRepo.Update(ctx, sub); err != nil {
		return nil, nil, err
	}

	for _, li := range lineItems {
		priceID := sources[li.ID].ID
		if params.MarkupPercent != nil {
			if priceID, err = createMarkupPrice(ctx, sp, sources[li.ID], *params.MarkupPercent, sub.ID); err != nil {
				return nil, nil, err
			}
		}

		from := markupEffectiveFrom(li, effective)
		req := dto.UpdateSubscriptionLineItemRequest{PriceID: priceID, EffectiveFrom: &from}
		created, ended, err := s.subscriptionService.versionLineItemFrom(ctx, sub, li.ID, req, from)
		if err != nil {
			return nil, nil, err
		}
		changed = append(changed, changedLineItemPair(ended, created, from, created.EndDate)...)
	}
	return changed, sub, nil
}

// markupEffectiveFrom is when a line item moves to its new price: now, or its own start for a line that has
// not started yet, which the line item update requires.
func markupEffectiveFrom(li *subscription.SubscriptionLineItem, now time.Time) time.Time {
	if li.StartDate.After(now) {
		return li.StartDate
	}
	return now
}

// previewMarkupModification lists the line items the change would end and the versions that would continue
// them, as execute reports them. Usage is billed in arrears, so the change raises no invoice.
func (s *subscriptionModificationService) previewMarkupModification(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyMarkupParams,
) (*dto.SubscriptionModifyResponse, error) {
	current, err := s.serviceParams.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	now, err := s.markupChangeTime(ctx, current, params)
	if err != nil {
		return nil, err
	}
	lineItems, sources, sub, err := s.resolveMarkupChange(ctx, subscriptionID, params, now)
	if err != nil {
		return nil, err
	}

	changed := make([]dto.ChangedLineItem, 0, 2*len(lineItems))
	for _, li := range lineItems {
		from := markupEffectiveFrom(li, now)
		// The new price does not exist until execute builds it; preview names the price it is built from.
		created := &subscription.SubscriptionLineItem{
			ID:       previewCreatedID,
			PriceID:  sources[li.ID].ID,
			Quantity: li.Quantity,
		}
		changed = append(changed, changedLineItemPair(li, created, from, li.EndDate)...)
	}

	subResp, err := s.subscriptionService.GetSubscription(ctx, sub.ID)
	if err != nil {
		return nil, err
	}

	resp := &dto.SubscriptionModifyResponse{
		Subscription:     subResp,
		ChangedResources: dto.ChangedResources{LineItems: changed},
	}
	if params.ChangeAt != nil && *params.ChangeAt == types.ScheduleTypePeriodEnd {
		resp.IsScheduled = true
		resp.ScheduledAt = &now
	}
	return resp, nil
}

func isMarkupChangeCandidate(li *subscription.SubscriptionLineItem, effective time.Time) bool {
	if li.Status != types.StatusPublished || li.PriceType != types.PRICE_TYPE_USAGE {
		return false
	}
	if li.EntityType != types.SubscriptionLineItemEntityTypePlan && li.EntityType != types.SubscriptionLineItemEntityTypeAddon {
		return false
	}
	if !li.EndDate.IsZero() && !li.EndDate.After(effective) {
		return false
	}
	return true
}

// resolveMarkupChange validates the change and returns the usage line items it moves, with the plan or
// addon price each one is priced from, keyed by line item ID.
func (s *subscriptionModificationService) resolveMarkupChange(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyMarkupParams,
	effective time.Time,
) ([]*subscription.SubscriptionLineItem, map[string]*dto.PriceResponse, *subscription.Subscription, error) {
	sp := s.serviceParams
	sub, err := loadSubscriptionForLineChange(ctx, sp, subscriptionID)
	if err != nil {
		return nil, nil, nil, err
	}

	if params.Action == dto.SubModifyMarkupActionRemove && sub.MarkupPercent == nil {
		return nil, nil, nil, ierr.NewError("subscription has no markup").
			WithHint("This subscription has no markup to remove").
			WithReportableDetails(map[string]any{"subscription_id": sub.ID}).
			Mark(ierr.ErrValidation)
	}

	phaseFilter := types.NewSubscriptionPhaseFilter()
	phaseFilter.SubscriptionIDs = []string{sub.ID}
	phaseCount, err := sp.SubscriptionPhaseRepo.Count(ctx, phaseFilter)
	if err != nil {
		return nil, nil, nil, err
	}
	if phaseCount > 0 {
		return nil, nil, nil, ierr.NewError("subscription has phases").
			WithHint("A markup cannot be used on a subscription with phases").
			WithReportableDetails(map[string]any{"subscription_id": sub.ID}).
			Mark(ierr.ErrValidation)
	}

	if err := s.checkPricesSynced(ctx, sub, effective); err != nil {
		return nil, nil, nil, err
	}

	if params.MarkupPercent != nil && sub.MarkupPercent != nil && params.MarkupPercent.Equal(*sub.MarkupPercent) {
		return nil, nil, nil, ierr.NewError("markup unchanged").
			WithHintf("This subscription's markup is already %s%%", sub.MarkupPercent.String()).
			WithReportableDetails(map[string]any{"subscription_id": sub.ID, "markup_percent": sub.MarkupPercent.String()}).
			Mark(ierr.ErrValidation)
	}

	priceService := NewPriceService(sp)
	sources := make(map[string]*dto.PriceResponse)
	var lineItems []*subscription.SubscriptionLineItem
	for _, li := range sub.LineItems {
		if !isMarkupChangeCandidate(li, effective) {
			continue
		}

		current, err := priceService.GetPrice(ctx, li.PriceID)
		if err != nil {
			return nil, nil, nil, err
		}

		source := current
		if current.EntityType == types.PRICE_ENTITY_TYPE_SUBSCRIPTION {
			// A subscription price with no source is a hand-typed override; the markup leaves it alone.
			if !current.IsMarkedUp() {
				continue
			}

			source, err = priceService.GetPrice(ctx, current.OverriddenPriceID)
			if err != nil {
				return nil, nil, nil, err
			}
		} else if params.MarkupPercent == nil {
			continue
		}

		// A line with a scheduled next version is edited through that version, as the line item update requires.
		if successor, err := s.subscriptionService.findPublishedSuccessor(ctx, li); err != nil {
			return nil, nil, nil, err
		} else if successor != nil {
			return nil, nil, nil, alreadyScheduledVersionError(li.ID, successor.ID)
		}

		sources[li.ID] = source
		lineItems = append(lineItems, li)
	}

	if err := s.checkMarkupPriceCommitments(ctx, sub, lineItems, effective); err != nil {
		return nil, nil, nil, err
	}
	return lineItems, sources, sub, nil
}

// checkPricesSynced refuses a markup change while the subscription is behind on a plan or addon price
// change: the new rates would be built on prices the subscription has not been moved to yet.
func (s *subscriptionModificationService) checkPricesSynced(ctx context.Context, sub *subscription.Subscription, effective time.Time) error {
	sp := s.serviceParams
	planSequence, err := sp.PlanPriceSyncRepo.CurrentPlanSequence(ctx, sub.PlanID)
	if err != nil {
		return err
	}
	if sub.SyncedPriceSequence < planSequence {
		return ierr.NewError("plan prices have changed since the subscription was last synced").
			WithHint("The plan's prices have changed. Run price sync for the plan, then change the markup.").
			WithReportableDetails(map[string]any{"subscription_id": sub.ID, "plan_id": sub.PlanID}).
			Mark(ierr.ErrValidation)
	}

	// Associations that start later are checked too: the change reprices their lines.
	associations, err := sp.AddonAssociationRepo.List(ctx, &types.AddonAssociationFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		EntityType:  lo.ToPtr(types.AddonAssociationEntityTypeSubscription),
		EntityIDs:   []string{sub.ID},
	})
	if err != nil {
		return err
	}
	for _, association := range associations {
		if association.EndDate != nil && !association.EndDate.After(effective) {
			continue
		}
		addonSequence, err := sp.AddonPriceSyncRepo.CurrentAddonSequence(ctx, association.AddonID)
		if err != nil {
			return err
		}
		if association.SyncedPriceSequence < addonSequence {
			return ierr.NewError("addon prices have changed since the subscription was last synced").
				WithHint("An add-on's prices have changed. Run price sync for the add-on, then change the markup.").
				WithReportableDetails(map[string]any{"subscription_id": sub.ID, "addon_id": association.AddonID}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// A markup replaces price IDs while keeping meters and groups. Check the whole
// set together so two moving lines cannot count as coverage for each other.
func (s *subscriptionModificationService) checkMarkupPriceCommitments(
	ctx context.Context, sub *subscription.Subscription, moving []*subscription.SubscriptionLineItem, effective time.Time,
) error {
	if len(moving) == 0 {
		return nil
	}
	active, err := s.serviceParams.CommitmentRepo.List(ctx, commitment.NewSubscriptionFilter(sub.ID, types.CommitmentStatusActive))
	if err != nil {
		return err
	}
	if len(active) == 0 {
		return nil
	}
	movingIDs := lo.KeyBy(moving, func(li *subscription.SubscriptionLineItem) string { return li.ID })
	for _, c := range active {
		if !c.Binding || c.ScopeEntityType != types.CommitmentScopePrice {
			continue
		}
		end := termEnd(sub, c)
		from := maxTime(effective, c.StartDate)
		if endReached(end, from) {
			continue
		}
		moved := false
		var remaining []*subscription.SubscriptionLineItem
		for _, li := range sub.LineItems {
			if li.Status != types.StatusPublished || li.PriceType != types.PRICE_TYPE_USAGE || li.PriceID != c.ScopeEntityID {
				continue
			}
			if _, ok := movingIDs[li.ID]; ok {
				moved = true
				continue
			}
			remaining = append(remaining, li)
		}
		if moved {
			if gap, uncovered := coverageGap(remaining, from, end); uncovered {
				return ierr.Validationf("Changing the markup breaks binding commitment %s's price coverage at %s. Keep a covering line through the term or terminate the commitment first.", c.ID, gap.Format(time.RFC3339))
			}
		}
	}
	return nil
}
