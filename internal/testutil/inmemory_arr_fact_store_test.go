package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/arrfact"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func arrFactCtx(tenantID, envID string) context.Context {
	ctx := context.Background()
	ctx = context.WithValue(ctx, types.CtxTenantID, tenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, envID)
	return ctx
}

func TestInMemoryARRFactStore(t *testing.T) {
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	apr := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	makeFact := func(id, subID, lineID string, segStart time.Time, segEnd *time.Time, gross int64) *arrfact.ARRFact {
		return arrfact.NewBuilder(nil).
			WithID(id).
			WithCustomerID("cust_1").
			WithSubscriptionID(subID).
			WithPlanID(lo.ToPtr("plan_1")).
			WithProductID(lo.ToPtr("prod_1")).
			WithLineType(types.ARRLineTypeSubscriptionLineItem).
			WithLineID(lineID).
			WithSegStart(segStart).
			WithSegEnd(segEnd).
			WithCurrency("USD").
			WithGrossARR(decimal.NewFromInt(gross)).
			WithDiscountARR(decimal.Zero).
			Build()
	}

	t.Run("noop on empty diff", func(t *testing.T) {
		store := NewInMemoryARRFactStore()
		ctx := arrFactCtx("t1", "e1")

		require.NoError(t, store.ApplyDiff(ctx, nil, nil))
		got, err := store.ListBySubscription(ctx, "sub_1")
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("insert and list ordered by line_id and seg_start", func(t *testing.T) {
		store := NewInMemoryARRFactStore()
		ctx := arrFactCtx("t1", "e1")

		err := store.ApplyDiff(ctx, []*arrfact.ARRFact{
			makeFact("arr_2", "sub_1", "sli_b", jan, nil, 600),
			makeFact("arr_3", "sub_1", "sli_a", apr, nil, 1500),
			makeFact("arr_1", "sub_1", "sli_a", jan, &apr, 1200),
			makeFact("arr_other", "sub_2", "sli_x", jan, nil, 900),
		}, nil)
		require.NoError(t, err)

		got, err := store.ListBySubscription(ctx, "sub_1")
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.Equal(t, []string{"arr_1", "arr_3", "arr_2"}, []string{got[0].ID(), got[1].ID(), got[2].ID()})
	})

	t.Run("upsert on segment key preserves id and clears nullable fields", func(t *testing.T) {
		store := NewInMemoryARRFactStore()
		ctx := arrFactCtx("t1", "e1")

		require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{
			makeFact("arr_orig", "sub_1", "sli_1", jan, &apr, 1200),
		}, nil))

		updated := arrfact.NewBuilder(makeFact("arr_new_id", "sub_1", "sli_1", jan, nil, 1800)).
			WithProductID(nil).
			WithDiscountARR(decimal.NewFromInt(100)).
			Build()
		require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{updated}, nil))

		got, err := store.ListBySubscription(ctx, "sub_1")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "arr_orig", got[0].ID())
		assert.Nil(t, got[0].SegEnd())
		assert.Nil(t, got[0].ProductID())
		assert.True(t, got[0].GrossARR().Equal(decimal.NewFromInt(1800)))
		assert.True(t, got[0].DiscountARR().Equal(decimal.NewFromInt(100)))
	})

	t.Run("delete removes only specified ids", func(t *testing.T) {
		store := NewInMemoryARRFactStore()
		ctx := arrFactCtx("t1", "e1")

		require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{
			makeFact("arr_1", "sub_1", "sli_1", jan, &apr, 1200),
			makeFact("arr_2", "sub_1", "sli_1", apr, nil, 1500),
		}, nil))

		require.NoError(t, store.ApplyDiff(ctx, nil, []string{"arr_1"}))

		got, err := store.ListBySubscription(ctx, "sub_1")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "arr_2", got[0].ID())
	})

	t.Run("tenant and environment isolation", func(t *testing.T) {
		store := NewInMemoryARRFactStore()
		ctxA := arrFactCtx("t1", "e1")
		ctxOtherTenant := arrFactCtx("t2", "e1")
		ctxOtherEnv := arrFactCtx("t1", "e2")

		require.NoError(t, store.ApplyDiff(ctxA, []*arrfact.ARRFact{
			makeFact("arr_a", "sub_1", "sli_1", jan, nil, 1200),
		}, nil))

		gotOtherTenant, err := store.ListBySubscription(ctxOtherTenant, "sub_1")
		require.NoError(t, err)
		assert.Empty(t, gotOtherTenant)

		gotOtherEnv, err := store.ListBySubscription(ctxOtherEnv, "sub_1")
		require.NoError(t, err)
		assert.Empty(t, gotOtherEnv)

		// Delete from another tenant or environment must not touch ctxA's row.
		require.NoError(t, store.ApplyDiff(ctxOtherTenant, nil, []string{"arr_a"}))
		require.NoError(t, store.ApplyDiff(ctxOtherEnv, nil, []string{"arr_a"}))

		// Upsert same (line_id, seg_start) in another env creates a separate row.
		require.NoError(t, store.ApplyDiff(ctxOtherEnv, []*arrfact.ARRFact{
			makeFact("arr_b", "sub_1", "sli_1", jan, nil, 9999),
		}, nil))

		gotA, err := store.ListBySubscription(ctxA, "sub_1")
		require.NoError(t, err)
		require.Len(t, gotA, 1)
		assert.Equal(t, "arr_a", gotA[0].ID())
		assert.True(t, gotA[0].GrossARR().Equal(decimal.NewFromInt(1200)))
	})
}
