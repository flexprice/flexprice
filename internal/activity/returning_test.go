package activity

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/checkoutsession"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/stretchr/testify/require"
)

func returningClient(f *recordingDriver) *ent.Client { return ent.NewClient(ent.Driver(f)) }

func quotedColumns(cols []string) string {
	return `"` + strings.Join(cols, `", "`) + `"`
}

func TestSaveReturning_SQLParity(t *testing.T) {
	ctx := context.Background()
	build := func(c *ent.Client) *ent.CheckoutSessionUpdate {
		return c.CheckoutSession.Update().Where(predicate.CheckoutSession(checkoutsession.IDIn("a", "b"))).SetFailureReason("x").SetUpdatedAt(fixedTime)
	}

	plain := newRecordingDriver()
	_, err := build(returningClient(plain)).Save(ctx)
	require.NoError(t, err)
	require.Len(t, plain.execs, 1)

	ret := newRecordingDriver()
	ret.columns = checkoutsession.Columns
	_, err = build(returningClient(ret)).SaveReturning(ctx)
	require.NoError(t, err)
	require.Empty(t, ret.execs)
	require.Len(t, ret.queries, 1)

	require.Equal(t, plain.execs[0].Query+" RETURNING "+quotedColumns(checkoutsession.Columns), ret.queries[0].Query)
	require.Equal(t, plain.execs[0].Args, ret.queries[0].Args)
}

func TestExecReturning_SQLParity(t *testing.T) {
	ctx := context.Background()
	build := func(c *ent.Client) *ent.CheckoutSessionDelete {
		return c.CheckoutSession.Delete().Where(predicate.CheckoutSession(checkoutsession.ID("a")))
	}

	plain := newRecordingDriver()
	_, err := build(returningClient(plain)).Exec(ctx)
	require.NoError(t, err)

	ret := newRecordingDriver()
	ret.columns = checkoutsession.Columns
	_, err = build(returningClient(ret)).ExecReturning(ctx)
	require.NoError(t, err)

	require.Equal(t, plain.execs[0].Query+" RETURNING "+quotedColumns(checkoutsession.Columns), ret.queries[0].Query)
	require.Equal(t, plain.execs[0].Args, ret.queries[0].Args)
}

func TestSaveReturning_HookReceivesRows(t *testing.T) {
	f := newRecordingDriver()
	f.columns = []string{checkoutsession.FieldID, checkoutsession.FieldFailureReason}
	f.rows = []map[string]any{
		{checkoutsession.FieldID: "cs_1", checkoutsession.FieldFailureReason: "x"},
		{checkoutsession.FieldID: "cs_2", checkoutsession.FieldFailureReason: "x"},
	}
	c := returningClient(f)

	var seen any
	c.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			v, err := next.Mutate(ctx, m)
			seen = v
			return v, err
		})
	})

	got, err := c.CheckoutSession.Update().Where(predicate.CheckoutSession(checkoutsession.IDIn("cs_1", "cs_2"))).SetFailureReason("x").SaveReturning(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "cs_1", got[0].ID)
	require.Equal(t, "x", *got[1].FailureReason)
	require.Equal(t, got, seen.([]*ent.CheckoutSession))
}

var fixedTime = time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
