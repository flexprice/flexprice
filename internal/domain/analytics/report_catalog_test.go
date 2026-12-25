package analytics

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestReportQueryOffsetValidation(t *testing.T) {
	e, ok := LookupReport(string(types.MetricInvoiceTotal))
	require.True(t, ok)
	base := ReportQuery{Shape: string(types.ShapeBreakdown), Dimensions: []string{"customer_id"}, Limit: 10, Offset: 10}
	require.NoError(t, base.ValidateAgainst(e, 1000))

	noLimit := base
	noLimit.Limit = 0
	require.Error(t, noLimit.ValidateAgainst(e, 1000))

	negative := base
	negative.Offset = -1
	require.Error(t, negative.ValidateAgainst(e, 1000))

	sorted := base
	sorted.Sort = []ReportQuerySort{{Field: "customer_id", Dir: "asc"}}
	require.Error(t, sorted.ValidateAgainst(e, 1000))
}
