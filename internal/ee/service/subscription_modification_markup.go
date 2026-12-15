package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *subscriptionModificationService) executeMarkupModification(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyMarkupParams,
) (*dto.SubscriptionModifyResponse, error) {
	sp := s.serviceParams
	var sub *subscription.Subscription
	var lineItems []*subscription.SubscriptionLineItem
	var changed []dto.ChangedLineItem
	err := sp.DB.WithTx(ctx, func(ctx context.Context) error {
		// The lock makes concurrent markup changes on one subscription run one after the other, and holds
		// back a price sync's stamp, so the change is validated and written against the same line items.
		if _, err := sp.SubRepo.GetForUpdate(ctx, subscriptionID); err != nil {
			return err
		}

		effective := clock.Now()
		var sources map[string]*dto.PriceResponse
		var err error
		sub, lineItems, sources, err = s.resolveMarkupChange(ctx, subscriptionID, params, effective)
		if err != nil {
			return err
		}
		if markupUnchanged(sub, params) {
			return nil
		}

		if err := sp.SubRepo.UpdateMarkupPercent(ctx, sub.ID, params.MarkupPercent); err != nil {
			return err
		}

		priceService := NewPriceService(sp)
		for _, li := range lineItems {
			source := sources[li.ID]
			priceID := source.ID
			if params.MarkupPercent != nil {
				req, err := buildMarkupPriceRequest(source, *params.MarkupPercent, sub.ID)
				if err != nil {
					return err
				}

				created, err := priceService.CreatePrice(ctx, *req)
				if err != nil {
					return err
				}

				priceID = created.ID
			}

			moved, err := s.subscriptionService.moveLineItemToPrice(ctx, sub, li.ID, priceID, effective)
			if err != nil {
				return err
			}

			changed = append(changed, moved...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if markupUnchanged(sub, params) {
		subResp, err := s.subscriptionService.GetSubscription(ctx, sub.ID)
		if err != nil {
			return nil, err
		}
		return &dto.SubscriptionModifyResponse{Subscription: subResp}, nil
	}

	sp.Logger.Info(ctx, "changed subscription markup",
		"subscription_id", sub.ID,
		"action", params.Action,
		"line_items_moved", len(lineItems),
	)
	NotifySubscriptionChanged(ctx, sp, sub.ID)
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, sub.ID)

	subResp, err := s.subscriptionService.GetSubscription(ctx, sub.ID)
	if err != nil {
		return nil, err
	}

	return &dto.SubscriptionModifyResponse{
		Subscription:     subResp,
		ChangedResources: dto.ChangedResources{LineItems: changed},
	}, nil
}

// previewMarkupModification lists the line items the change would end from now. Usage is billed in
// arrears, so the change raises no invoice.
func (s *subscriptionModificationService) previewMarkupModification(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyMarkupParams,
) (*dto.SubscriptionModifyResponse, error) {
	effective := clock.Now()
	sub, lineItems, sources, err := s.resolveMarkupChange(ctx, subscriptionID, params, effective)
	if err != nil {
		return nil, err
	}

	changed := make([]dto.ChangedLineItem, 0, len(lineItems))
	for _, li := range lineItems {
		entry := dto.ChangedLineItem{
			ID:           li.ID,
			PriceID:      li.PriceID,
			Quantity:     li.Quantity,
			StartDate:    optionalTimePtr(li.StartDate),
			EndDate:      &effective,
			ChangeAction: dto.ChangedLineItemActionEnded,
		}
		if !li.StartDate.Before(effective) {
			entry.EndDate = optionalTimePtr(li.EndDate)
			entry.ChangeAction = dto.ChangedLineItemActionUpdated
			changed = append(changed, entry)
			continue
		}

		changed = append(changed, entry, dto.ChangedLineItem{
			ID:           previewCreatedID,
			PriceID:      sources[li.ID].ID,
			Quantity:     li.Quantity,
			StartDate:    &effective,
			EndDate:      optionalTimePtr(li.EndDate),
			ChangeAction: dto.ChangedLineItemActionCreated,
		})
	}

	subResp, err := s.subscriptionService.GetSubscription(ctx, sub.ID)
	if err != nil {
		return nil, err
	}

	return &dto.SubscriptionModifyResponse{
		Subscription:     subResp,
		ChangedResources: dto.ChangedResources{LineItems: changed},
	}, nil
}

// resolveMarkupChange validates the change and returns the usage line items it moves, with the plan or
// addon price each one is priced from, keyed by line item ID.
func (s *subscriptionModificationService) resolveMarkupChange(
	ctx context.Context,
	subscriptionID string,
	params *dto.SubModifyMarkupParams,
	effective time.Time,
) (*subscription.Subscription, []*subscription.SubscriptionLineItem, map[string]*dto.PriceResponse, error) {
	sp := s.serviceParams
	sub, err := loadActiveSubscription(ctx, sp, subscriptionID)
	if err != nil {
		return nil, nil, nil, err
	}

	if params.Action == dto.SubModifyMarkupActionRemove && sub.MarkupPercent == nil {
		return nil, nil, nil, ierr.NewError("subscription has no markup").
			WithHint("This subscription has no markup to remove").
			WithReportableDetails(map[string]any{"subscription_id": sub.ID}).
			Mark(ierr.ErrValidation)
	}

	for _, li := range sub.LineItems {
		if li.SubscriptionPhaseID != nil {
			return nil, nil, nil, ierr.NewError("subscription has phases").
				WithHint("A markup cannot be used on a subscription with phases").
				WithReportableDetails(map[string]any{"subscription_id": sub.ID}).
				Mark(ierr.ErrValidation)
		}
	}

	if err := s.checkPricesSynced(ctx, sub); err != nil {
		return nil, nil, nil, err
	}

	if markupUnchanged(sub, params) {
		return sub, nil, nil, nil
	}

	priceService := NewPriceService(sp)
	sources := make(map[string]*dto.PriceResponse)
	var lineItems []*subscription.SubscriptionLineItem
	for _, li := range sub.LineItems {
		if li.Status != types.StatusPublished || li.PriceType != types.PRICE_TYPE_USAGE {
			continue
		}
		if li.EntityType != types.SubscriptionLineItemEntityTypePlan && li.EntityType != types.SubscriptionLineItemEntityTypeAddon {
			continue
		}
		if !li.EndDate.IsZero() && !li.EndDate.After(effective) {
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

			source, err = priceService.GetPrice(ctx, current.MarkupSourcePriceID)
			if err != nil {
				return nil, nil, nil, err
			}
		} else if params.MarkupPercent == nil {
			continue
		}

		sources[li.ID] = source
		lineItems = append(lineItems, li)
	}

	return sub, lineItems, sources, nil
}

// markupUnchanged reports whether the change sets the percentage the subscription already has.
func markupUnchanged(sub *subscription.Subscription, params *dto.SubModifyMarkupParams) bool {
	return params.MarkupPercent != nil && sub.MarkupPercent != nil && params.MarkupPercent.Equal(*sub.MarkupPercent)
}

// checkPricesSynced refuses a markup change while the subscription is behind on a plan or addon price
// change: the new rates would be built on prices the subscription has not been moved to yet.
func (s *subscriptionModificationService) checkPricesSynced(ctx context.Context, sub *subscription.Subscription) error {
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

	associations, err := s.subscriptionService.activeAddonAssociations(ctx, sub.ID)
	if err != nil {
		return err
	}
	for _, association := range associations {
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
