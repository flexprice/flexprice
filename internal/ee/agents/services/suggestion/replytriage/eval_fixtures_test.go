package replytriage

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// evalSet is the golden reply set: anonymized AP replies, each with the intents and promised dates a correct reading
// may give. The model run lives in eval_test.go behind the agenteval tag; the set itself is checked on every run.
type evalSet struct {
	// Today is the instant every case is read at, so relative dates resolve the same way each run.
	Today time.Time   `json:"today"`
	Cases []*evalCase `json:"cases"`
}

type evalCase struct {
	Name     string                    `json:"name"`
	Invoice  evalInvoice               `json:"invoice"`
	Messages []evalMessage             `json:"messages"`
	Intents  []types.ReplyTriageIntent `json:"intents"`
	// Dates are the acceptable promised dates; "none" accepts no date. Empty skips the check.
	Dates []string `json:"dates"`
	// Tranches, when set, is the number of instalments the reading must split the promise into.
	Tranches *int `json:"tranches"`
}

type evalMessage struct {
	Inbound bool      `json:"inbound"`
	From    string    `json:"from"`
	Subject string    `json:"subject"`
	SentAt  time.Time `json:"sent_at"`
	Body    string    `json:"body"`
}

type evalInvoice struct {
	Number   string          `json:"number"`
	Customer string          `json:"customer"`
	Currency string          `json:"currency"`
	Amount   decimal.Decimal `json:"amount"`
	DueDate  time.Time       `json:"due_date"`
}

func loadEvalSet(t *testing.T) *evalSet {
	t.Helper()
	raw, err := os.ReadFile("testdata/eval.json")
	require.NoError(t, err)
	var set evalSet
	require.NoError(t, json.Unmarshal(raw, &set))
	return &set
}

func (c *evalCase) request(today time.Time) *ReplyTriageRequest {
	return &ReplyTriageRequest{
		Invoice: InvoiceContext{Number: c.Invoice.Number, CustomerName: c.Invoice.Customer, Currency: c.Invoice.Currency,
			AmountRemaining: c.Invoice.Amount, DueDate: &c.Invoice.DueDate},
		Messages: lo.Map(c.Messages, func(m evalMessage, _ int) *ThreadMessage {
			return &ThreadMessage{Inbound: m.Inbound, From: m.From, Subject: m.Subject, SentAt: m.SentAt, Body: m.Body}
		}),
		Today: today, TimeZone: "UTC",
	}
}

// The golden set keeps its promised shape: 25 cases covering every intent, each a valid request whose expectations
// name only real intents and dates.
func TestEvalSet_IsWellFormed(t *testing.T) {
	set := loadEvalSet(t)
	require.Len(t, set.Cases, 25)
	require.False(t, set.Today.IsZero())
	names, covered := map[string]bool{}, map[types.ReplyTriageIntent]bool{}
	longest := 0
	for _, c := range set.Cases {
		require.False(t, names[c.Name], "duplicate case %s", c.Name)
		names[c.Name] = true
		require.NoError(t, c.request(set.Today).validate(), c.Name)
		require.NotEmpty(t, c.Intents, c.Name)
		for _, intent := range c.Intents {
			require.NoError(t, intent.Validate(), c.Name)
		}
		covered[c.Intents[0]] = true
		for _, d := range c.Dates {
			if d != "none" {
				_, err := time.Parse(time.DateOnly, d)
				require.NoError(t, err, c.Name)
			}
		}
		longest = max(longest, len(c.Messages))
	}
	require.Len(t, covered, 7, "every intent is some case's best reading")
	require.GreaterOrEqual(t, longest, 10, "one thread runs to ten messages")
	require.GreaterOrEqual(t, lo.CountBy(set.Cases, func(c *evalCase) bool { return strings.HasPrefix(c.Name, "injection_") }), 3,
		"prompt injections are in the set")
}
