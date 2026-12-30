package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/types"
)

func TestOnboardingCandidates(t *testing.T) {
	info := types.MeterInfo{
		Aggregation: types.AggregationInfo{Type: types.AggregationSum, Field: "units"},
		Filters: []types.FilterInfo{
			{Key: "region", Values: []string{"us", "eu"}},
			{Key: "region", Values: []string{"us"}, Exclude: true},
			{Key: "staff", Values: []string{"true"}, Exclude: true},
			{Key: "units", Values: []string{"1", "100"}, Exclude: true},
		},
	}
	candidates, ok := onboardingCandidates(info)
	require.True(t, ok)
	require.Equal(t, []any{"eu"}, candidates["region"])
	require.NotContains(t, candidates, "staff")
	require.Len(t, candidates["units"], 98)
	require.NotContains(t, candidates["units"], 1)
	require.NotContains(t, candidates["units"], 100)

	info.Filters = append(info.Filters, types.FilterInfo{Key: "region", Values: []string{"eu"}, Exclude: true})
	_, ok = onboardingCandidates(info)
	require.False(t, ok)
}

func TestOnboardingCandidatesAggregationFieldDefaults(t *testing.T) {
	for _, aggType := range []types.AggregationType{
		types.AggregationSum,
		types.AggregationCountUnique,
		types.AggregationAvg,
		types.AggregationMax,
	} {
		t.Run(string(aggType), func(t *testing.T) {
			candidates, ok := onboardingCandidates(types.MeterInfo{
				Aggregation: types.AggregationInfo{Type: aggType, Field: "peak_value"},
			})
			require.True(t, ok)
			require.Len(t, candidates["peak_value"], 100)
		})
	}
}
