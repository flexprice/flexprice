package dto

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
)

func TestNewHostedInvoiceHidesLineItemMetadata(t *testing.T) {
	line := func() *InvoiceLineItemResponse {
		return &InvoiceLineItemResponse{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li", Metadata: types.Metadata{"internal": "note"}}}
	}
	inv := &InvoiceResponse{LineItems: []*InvoiceLineItemResponse{line()}, GroupedLineItems: []*InvoiceLineItemResponse{line()}}

	hosted := NewHostedInvoice(inv)

	assert.Equal(t, "li", hosted.LineItems[0].ID)
	assert.Empty(t, hosted.LineItems[0].Metadata)
	assert.Equal(t, "li", hosted.GroupedLineItems[0].ID)
	assert.Empty(t, hosted.GroupedLineItems[0].Metadata)
	assert.NotEmpty(t, inv.GroupedLineItems[0].Metadata, "the source invoice is not changed")
}
