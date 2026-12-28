package billingterm

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestNewInstalmentBuilder_CopiesInput(t *testing.T) {
	billOn := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	original := &Instalment{
		ID:               "binst_1",
		OwnerType:        types.BillingTermOwnerCommitment,
		OwnerID:          "cmt_1",
		Amount:           decimal.NewFromInt(100),
		BillOn:           billOn,
		InstalmentStatus: types.InstalmentStatusScheduled,
		Metadata:         types.Metadata{"k": "v"},
	}

	built := NewInstalmentBuilder(original).Build()
	built.Metadata["k"] = "changed"
	built.Metadata["extra"] = "added"
	built.Amount = decimal.NewFromInt(1)

	require.Equal(t, types.Metadata{"k": "v"}, original.Metadata)
	require.True(t, original.Amount.Equal(decimal.NewFromInt(100)))
	require.NotSame(t, original, built)
}
