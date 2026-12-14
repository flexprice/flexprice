//go:build pgintegration

package ent_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// The invoice list's currency filter ignores case, and the customer name-prefix filter matches ignoring case with LIKE
// wildcards in a prefix taken literally.
func TestInvoiceCurrencyAndCustomerNamePrefixFilters(t *testing.T) {
	f := newReminderFixture(t)
	log := logger.NewNoopLogger()
	customerID := "cust_cur_" + f.run
	f.insertCustomer(t, f.ctx, customerSpec{id: customerID, name: "Anc%le Co", email: "ancile@example.com"})
	// A name the prefix would match only if its % were a wildcard.
	f.insertCustomer(t, f.ctx, customerSpec{id: "cust_wild_" + f.run, name: "Ancile Co", email: "ancile-wild@example.com"})
	f.insertInvoice(t, f.ctx, invSpec{id: "inv_cur_open_" + f.run, customer: customerID, currency: "usd", invoiceStatus: "FINALIZED",
		paymentStatus: string(types.PaymentStatusPending), number: "CUR-1-" + f.run, total: 100, remaining: 100})
	_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, `UPDATE invoices SET subtotal = amount_due, total = amount_due, total_tax = 0,
		total_discount = 0, adjustment_amount = 0, refunded_amount = 0, total_prepaid_credits_applied = 0 WHERE customer_id = $1`, customerID)
	require.NoError(t, err)

	byName := types.NewNoLimitCustomerFilter()
	// Upper case finds "Anc%le Co"; "Ancile Co" is found only if the % is a wildcard instead of a literal.
	byName.NamePrefixes = []string{"ANC%LE"}
	named, err := entrepo.NewCustomerRepository(f.client, log, cache.NewRedisCache()).List(f.ctx, byName)
	require.NoError(t, err)
	require.Len(t, named, 1)
	require.Equal(t, customerID, named[0].ID)

	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID, filter.Currency, filter.SkipLineItems = customerID, "USD", true
	byCurrency, err := entrepo.NewInvoiceRepository(f.client, log).List(f.ctx, filter)
	require.NoError(t, err)
	require.Len(t, byCurrency, 1)
}
