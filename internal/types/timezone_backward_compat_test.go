package types

// Backward-compatibility invariant for the timezone feature:
//
// Before the feature, all billing-date math ran in UTC. The feature must not
// change behaviour for customers without a timezone. Concretely, for every date
// helper, passing Timezone == "" (what legacy callers effectively used) and
// Timezone == "UTC" must produce IDENTICAL results, and those results must match
// the known pre-feature UTC boundaries.
