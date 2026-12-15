package types

// AggregationType is a type for the type of aggregation to be performed on a meter
// This is used to determine which aggregator to use when querying the database
type AggregationType string

const (
	AggregationCount             AggregationType = "COUNT"
	AggregationSum               AggregationType = "SUM"
	AggregationAvg               AggregationType = "AVG"
	AggregationCountUnique       AggregationType = "COUNT_UNIQUE"
	AggregationLatest            AggregationType = "LATEST"
	AggregationSumWithMultiplier AggregationType = "SUM_WITH_MULTIPLIER" // Sum with a multiplier - [sum(value) * multiplier]
	AggregationMax               AggregationType = "MAX"
	AggregationWeightedSum       AggregationType = "WEIGHTED_SUM"
)

func (t AggregationType) Validate() bool {
	switch t {
	case AggregationCount,
		AggregationSum,
		AggregationAvg,
		AggregationCountUnique,
		AggregationLatest,
		AggregationSumWithMultiplier,
		AggregationMax,
		AggregationWeightedSum:
		return true
	default:
		return false
	}
}

// RequiresField returns true if the aggregation type requires a field
func (t AggregationType) RequiresField() bool {
	switch t {
	case AggregationCount:
		return false
	default:
		return true
	}
}

// Additive reports whether aggregating a union of disjoint event sets equals summing their aggregations.
func (t AggregationType) Additive() bool {
	switch t {
	case AggregationSum,
		AggregationSumWithMultiplier,
		AggregationWeightedSum,
		AggregationCount:
		return true
	default:
		return false
	}
}

// AdditiveAcrossWindows reports whether usage points can be summed across billing windows.
// Weighted sums use the group's range usage when allocating billed amounts.
func (t AggregationType) AdditiveAcrossWindows() bool {
	return t == AggregationSum || t == AggregationCount || t == AggregationSumWithMultiplier
}

// SupportsExpression returns true if the aggregation type can accept a
// CEL expression to compute per-event quantity. Types that require a
// string discriminator (COUNT_UNIQUE), have no per-event quantity at all
// (COUNT), or carry their own multi-field semantics
// (SUM_WITH_MULTIPLIER, WEIGHTED_SUM) reject expressions.
func (t AggregationType) SupportsExpression() bool {
	switch t {
	case AggregationSum,
		AggregationAvg,
		AggregationMax,
		AggregationLatest:
		return true
	default:
		return false
	}
}
