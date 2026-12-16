package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/arrfact"
	ierr "github.com/flexprice/flexprice/internal/errors"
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

	makeFact := func(id, subID, productID string, segStart time.Time, segEnd *time.Time, gross int64) *arrfact.ARRFact {
		return arrfact.NewBuilder(nil).
			WithID(id).
			WithCustomerID("cust_1").
			WithSubscriptionID(subID).
			WithPlanID(lo.ToPtr("plan_1")).
			WithProductID(productID).
			WithSegmentStart(segStart).
			WithSegmentEnd(segEnd).
			WithCurrency("USD").
			WithGrossAmount(decimal.NewFromInt(gross)).
			WithDiscountApplied(decimal.Zero).
			Build()
	}

	tests := []struct {
		name string
		run  func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context)
	}{
		{
			name: "noop on empty diff",
			run: func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context) {
				require.NoError(t, store.ApplyDiff(ctx, nil, nil))
				got, err := store.ListBySubscription(ctx, "sub_1")
				require.NoError(t, err)
				assert.Empty(t, got)
			},
		},
		{
			name: "insert and list ordered by product_id and segment_start",
			run: func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context) {
				require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{
					makeFact("arr_2", "sub_1", "prod_b", jan, nil, 600),
					makeFact("arr_3", "sub_1", "prod_a", apr, nil, 1500),
					makeFact("arr_1", "sub_1", "prod_a", jan, &apr, 1200),
					makeFact("arr_empty", "sub_1", "", jan, nil, 300),
					makeFact("arr_other", "sub_2", "prod_x", jan, nil, 900),
				}, nil))
				got, err := store.ListBySubscription(ctx, "sub_1")
				require.NoError(t, err)
				require.Len(t, got, 4)
				assert.Equal(t, []string{"arr_empty", "arr_1", "arr_3", "arr_2"}, []string{got[0].ID(), got[1].ID(), got[2].ID(), got[3].ID()})
			},
		},
		{
			name: "upsert on segment key preserves id and clears nullable fields",
			run: func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context) {
				require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{
					makeFact("arr_orig", "sub_1", "prod_1", jan, &apr, 1200),
				}, nil))
				updated := arrfact.NewBuilder(makeFact("arr_new_id", "sub_1", "prod_1", jan, nil, 1800)).
					WithPlanID(nil).
					WithDiscountApplied(decimal.NewFromInt(100)).
					Build()
				require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{updated}, nil))
				got, err := store.ListBySubscription(ctx, "sub_1")
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, "arr_orig", got[0].ID())
				assert.Nil(t, got[0].SegmentEnd())
				assert.Nil(t, got[0].PlanID())
				assert.True(t, got[0].GrossAmount().Equal(decimal.NewFromInt(1800)))
				assert.True(t, got[0].DiscountApplied().Equal(decimal.NewFromInt(100)))
			},
		},
		{
			name: "delete removes only specified ids",
			run: func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context) {
				require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{
					makeFact("arr_1", "sub_1", "prod_1", jan, &apr, 1200),
					makeFact("arr_2", "sub_1", "prod_1", apr, nil, 1500),
				}, nil))
				require.NoError(t, store.ApplyDiff(ctx, nil, []string{"arr_1"}))
				got, err := store.ListBySubscription(ctx, "sub_1")
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, "arr_2", got[0].ID())
			},
		},
		{
			name: "tenant and environment isolation",
			run: func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context) {
				ctxOtherTenant := arrFactCtx("t2", "e1")
				ctxOtherEnv := arrFactCtx("t1", "e2")
				require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{makeFact("arr_a", "sub_1", "prod_1", jan, nil, 1200)}, nil))
				gotT, err := store.ListBySubscription(ctxOtherTenant, "sub_1")
				require.NoError(t, err)
				assert.Empty(t, gotT)
				gotE, err := store.ListBySubscription(ctxOtherEnv, "sub_1")
				require.NoError(t, err)
				assert.Empty(t, gotE)
				require.NoError(t, store.ApplyDiff(ctxOtherTenant, nil, []string{"arr_a"}))
				require.NoError(t, store.ApplyDiff(ctxOtherEnv, nil, []string{"arr_a"}))
				require.NoError(t, store.ApplyDiff(ctxOtherEnv, []*arrfact.ARRFact{makeFact("arr_b", "sub_1", "prod_1", jan, nil, 9999)}, nil))
				gotA, err := store.ListBySubscription(ctx, "sub_1")
				require.NoError(t, err)
				require.Len(t, gotA, 1)
				assert.Equal(t, "arr_a", gotA[0].ID())
				assert.True(t, gotA[0].GrossAmount().Equal(decimal.NewFromInt(1200)))
			},
		},
		{
			name: "rejects duplicate id across different segment keys",
			run: func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context) {
				require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{makeFact("arr_dup", "sub_1", "prod_1", jan, nil, 1200)}, nil))
				err := store.ApplyDiff(arrFactCtx("t1", "e2"), []*arrfact.ARRFact{makeFact("arr_dup", "sub_1", "prod_1", jan, nil, 500)}, nil)
				require.Error(t, err)
				assert.True(t, ierr.IsDatabase(err))
			},
		},
		{
			name: "clones nullable pointers at store boundaries",
			run: func(t *testing.T, store *InMemoryARRFactStore, ctx context.Context) {
				end := apr
				require.NoError(t, store.ApplyDiff(ctx, []*arrfact.ARRFact{makeFact("arr_clone", "sub_1", "prod_1", jan, &end, 1200)}, nil))
				end = jan
				got, err := store.ListBySubscription(ctx, "sub_1")
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.True(t, got[0].SegmentEnd().Equal(apr))
				*got[0].SegmentEnd() = jan
				gotAgain, err := store.ListBySubscription(ctx, "sub_1")
				require.NoError(t, err)
				assert.True(t, gotAgain[0].SegmentEnd().Equal(apr))
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, NewInMemoryARRFactStore(), arrFactCtx("t1", "e1"))
		})
	}
}
