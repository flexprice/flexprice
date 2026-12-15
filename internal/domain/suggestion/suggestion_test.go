package suggestion

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestCustomerSuggestion_GetBestCustomerID(t *testing.T) {
	cand := func(id string, confidence int) *CustomerCandidate {
		return &CustomerCandidate{CustomerID: id, Evidence: &SuggestionEvidence{Confidence: confidence}}
	}
	for _, tt := range []struct {
		name string
		s    *CustomerSuggestion
		want string
	}{
		{name: "nil suggestion", s: nil, want: ""},
		{name: "no candidates", s: &CustomerSuggestion{}, want: ""},
		{name: "one candidate", s: &CustomerSuggestion{Candidates: []*CustomerCandidate{cand("a", 40)}}, want: "a"},
		{name: "highest wins in any order", s: &CustomerSuggestion{Candidates: []*CustomerCandidate{cand("a", 60), cand("b", 90), cand("c", 70)}}, want: "b"},
		{name: "a tie at the top picks the first", s: &CustomerSuggestion{Candidates: []*CustomerCandidate{cand("c", 50), cand("a", 80), cand("b", 80)}}, want: "a"},
		{name: "tie below the top still picks", s: &CustomerSuggestion{Candidates: []*CustomerCandidate{cand("a", 90), cand("b", 50), cand("c", 50)}}, want: "a"},
		{name: "nil candidate and evidence skipped", s: &CustomerSuggestion{Candidates: []*CustomerCandidate{nil, {CustomerID: "x"}, cand("a", 10)}}, want: "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.s.GetBestCustomerID())
		})
	}
}

// Upsert keeps one suggestion per type: a new one replaces the old of its type and leaves the others.
func TestSuggestions_Upsert(t *testing.T) {
	customer := &Suggestion{Type: types.SuggestionTypeCustomer}
	invoice := &Suggestion{Type: types.SuggestionTypeInvoice}
	newer := &Suggestion{Type: types.SuggestionTypeCustomer, Customer: &CustomerSuggestion{}}

	got := Suggestions{}.Upsert(customer).Upsert(invoice).Upsert(newer).Upsert(nil)
	require.Equal(t, Suggestions{newer, invoice}, got)
}
