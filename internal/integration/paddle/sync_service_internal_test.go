package paddle

import (
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
)

func TestPaddleCollapsedInvoiceDisplayName(t *testing.T) {
	tests := []struct {
		name     string
		inv      *invoice.Invoice
		fallback string
		want     string
	}{
		{
			name: "unlabelled taxed invoice keeps the line name",
			inv: &invoice.Invoice{
				Description:   "Invoice for advance charges - subscription subs_1",
				InvoiceNumber: lo.ToPtr("INV-99"),
			},
			fallback: "QA Team",
			want:     "QA Team",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, paddleCollapsedInvoiceDisplayName(tt.inv, tt.fallback))
		})
	}
}

func TestTruncatePaddlePriceName(t *testing.T) {
	assert.Len(t, []rune(truncatePaddlePriceName(strings.Repeat("é", 60))), paddlePriceNameMaxRunes)
	assert.Equal(t, "Seat", truncatePaddlePriceName("  Seat  "))
}
