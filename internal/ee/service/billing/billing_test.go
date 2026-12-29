package billing

import (
	"slices"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	"github.com/flexprice/flexprice/internal/types"
)

// Postgres returns rows with the same timestamp in any order, so a page can repeat some and skip others.
func TestEventsOfChangedReadsEveryDocumentOnce(t *testing.T) {
	ids := lo.Times(1200, func(int) string { return types.GenerateUUID() })
	slices.Sort(ids)

	list := func(page *types.QueryFilter) ([]string, error) {
		if page.GetStatus() != string(types.StatusPublished) {
			return nil, nil
		}
		rows := slices.Clone(ids)
		if page.GetSort() != "id" && page.GetOffset() > 0 {
			slices.Reverse(rows)
		}
		return lo.Slice(rows, page.GetOffset(), page.GetOffset()+page.GetLimit()), nil
	}
	events, err := eventsOfChanged(list, func(id string) []domainAccounting.Event {
		return []domainAccounting.Event{{SourceID: id}}
	})
	require.NoError(t, err)
	require.ElementsMatch(t, ids, lo.Map(events, func(e domainAccounting.Event, _ int) string { return e.SourceID }))
}
