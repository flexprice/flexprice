package dto

import (
	"testing"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestCreateCheckoutSessionRequestRejectsChangePlan(t *testing.T) {
	for _, includeAddon := range []bool{false, true} {
		name := "valid plan change"
		if includeAddon {
			name = "plan change with unrelated addon association"
		}
		t.Run(name, func(t *testing.T) {
			configuration := types.CheckoutConfiguration{
				ChangePlanParams: &types.ChangePlanParams{
					SubscriptionID:    "sub_123",
					FromPlanID:        "plan_current",
					TargetPlanID:      "plan_target",
					ProrationBehavior: types.ProrationBehaviorCreateProrations,
					AddonBehaviour:    types.EntityChangeBehaviourCarry,
					OnPendingSchedule: types.OnPendingSchedulePolicyReject,
					EffectiveAt:       time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
					ActorType:         types.ActorTypeCustomer,
					ActorID:           "customer_other",
					Source:            types.SourceCustomerPortal,
				},
			}
			if includeAddon {
				configuration.AddAddonParams = &types.AddAddonParams{
					SubscriptionID: "sub_other",
					Addons: []types.AddAddonRef{{
						AssociationID: "addon_assoc_other",
						AddonID:       "addon_other",
					}},
				}
			}
			request := CreateCheckoutSessionRequest{
				CustomerExternalID: "customer_123",
				Action:             types.CheckoutActionChangePlan,
				Configuration:      configuration,
				CheckoutParams: CheckoutParams{
					PaymentParams: PaymentParams{PaymentProvider: types.CheckoutPaymentProviderStripe},
				},
			}
			require.NoError(t, request.Action.Validate())
			require.NoError(t, request.CheckoutParams.Validate())
			require.NoError(t, configuration.Validate(request.Action))

			err := request.Validate()
			require.Error(t, err)
			require.True(t, ierr.IsValidation(err))
			require.Contains(t, err.Error(), "change_plan is not supported via create checkout session")
		})
	}
}
