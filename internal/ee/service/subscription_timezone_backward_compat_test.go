package service

import (
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Backward-compatibility / contract guarantees for subscription creation:
//   - the subscription always inherits the customer's timezone
//   - a timezone supplied in the subscription request is IGNORED (the customer record wins)
//   - a UTC customer's billing boundaries are the legacy UTC midnights (no behaviour change)

func (s *SubscriptionTimezoneTestSuite) TestSubscriptionIgnoresCallerSuppliedTimezone() {
	ctx := s.GetContext()

	// Customer is in New York; the subscription request will (wrongly) claim Kolkata.
	custResp, err := s.customerSvc.CreateCustomer(ctx, dto.CreateCustomerRequest{
		ExternalID: "ext-tz-ignore-caller",
		Name:       "NY Customer",
		Email:      "tz-ignore@example.com",
		Timezone:   "America/New_York",
	})
	s.Require().NoError(err)

	resp, err := s.subscriptionSvc.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         custResp.Customer.ID,
		PlanID:             s.planID,
		StartDate:          lo.ToPtr(time.Date(2024, 3, 1, 5, 0, 0, 0, time.UTC)), // NY local midnight
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		Timezone:           "Asia/Kolkata", // must be ignored
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	s.Equal("America/New_York", resp.Timezone,
		"subscription must inherit the customer timezone, ignoring the request-supplied value")
}
