package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionReferencePoint(t *testing.T) {
	cases := []struct {
		reason types.InvoiceBillingReason
		want   types.InvoiceReferencePoint
	}{
		{"", types.ReferencePointPeriodStart},
		{types.InvoiceBillingReasonSubscriptionCreate, types.ReferencePointPeriodStart},
		{types.InvoiceBillingReasonSubscriptionUpdate, types.ReferencePointPeriodStart},
		{types.InvoiceBillingReasonSubscriptionCycle, types.ReferencePointPeriodEnd},
		{types.InvoiceBillingReasonProration, types.ReferencePointCancel},
	}
	for _, c := range cases {
		require.Equal(t, c.want, subscriptionReferencePoint(c.reason), "reason %q", c.reason)
	}
}
