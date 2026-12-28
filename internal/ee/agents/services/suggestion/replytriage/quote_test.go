package replytriage

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestVerifyQuote(t *testing.T) {
	cases := []struct {
		name, body, quote string
		want              QuoteSpan
	}{
		{"exact", "Hi, we will pay on Friday. Thanks", "we will pay on Friday",
			QuoteSpan{Text: "we will pay on Friday", Start: 4, End: 25, StartUTF16: 4, EndUTF16: 25}},
		{"case and whitespace differ", "Hi,\nWe  will\tpay on FRIDAY.", "we will pay on friday",
			QuoteSpan{Text: "We  will\tpay on FRIDAY", Start: 4, End: 26, StartUTF16: 4, EndUTF16: 26}},
		{"hallucinated", "Hi, we will pay on Friday.", "we already paid", noQuote},
		{"empty quote", "Hi, we will pay on Friday.", "  ", noQuote},
		// "é" is one rune and one UTF-16 unit; "😀" is one rune but two UTF-16 units.
		{"accent and emoji before the quote", "Café 😀 — paiement vendredi", "paiement vendredi",
			QuoteSpan{Text: "paiement vendredi", Start: 9, End: 26, StartUTF16: 10, EndUTF16: 27}},
		{"emoji inside a fuzzy quote", "OK 😀  WE PAY 15 März", "😀 we pay 15 märz",
			QuoteSpan{Text: "😀  WE PAY 15 März", Start: 3, End: 20, StartUTF16: 3, EndUTF16: 21}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, VerifyQuote(tc.body, tc.quote))
		})
	}
}
