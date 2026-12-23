package replytriage

import (
	"net/mail"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// sanitize turns the model's answer into a payload it can be trusted with: an unknown intent, or one held with less
// than minConfidence, reads as unsure; dates, amounts and contacts that do not parse are dropped; text is capped.
func sanitize(req *ReplyTriageRequest, out *modelOutput) (types.ReplyTriagePayload, int) {
	confidence := max(0, min(maxConfidence, out.Confidence))
	intent := types.ReplyTriageIntent(out.Intent)
	if intent.Validate() != nil || confidence < minConfidence {
		intent = types.ReplyIntentUnsure
	}
	x := out.Extracted
	extracted := types.ReplyTriageExtracted{
		PromisedDate:      date(x.PromisedDate),
		PromisedAmount:    amount(lo.FromPtr(x.PromisedAmount)),
		Tranches:          tranches(x.Tranches),
		ClaimedPaymentRef: text(x.ClaimedPaymentRef),
		DisputeCategory:   text(x.DisputeCategory),
		NewContact:        contact(x.NewContact),
	}
	subject := truncateRunes(strings.TrimSpace(out.DraftReply.Subject), maxSubjectRunes)
	if subject == "" {
		subject = "Re: " + truncateRunes(req.newest().Subject, maxSubjectRunes-4)
	}
	return types.ReplyTriagePayload{
		Intent:          intent,
		SuggestedAction: suggestedActions[string(intent)],
		Extracted:       extracted,
		DraftReply:      types.ReplyDraft{Subject: subject, Body: truncateRunes(strings.TrimSpace(out.DraftReply.Body), maxBodyRunes)},
	}, confidence
}

func date(s *string) *string {
	if s == nil {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, strings.TrimSpace(*s)); err != nil {
		return nil
	}
	return lo.ToPtr(strings.TrimSpace(*s))
}

// amount is a positive decimal, or nil.
func amount(s string) *decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil || !d.IsPositive() {
		return nil
	}
	return &d
}

// tranches keeps the parts with a positive amount and a date; fewer than two parts is no split.
func tranches(in []modelTranche) []types.PromiseTranche {
	out := []types.PromiseTranche{}
	for _, t := range in {
		a, d := amount(t.Amount), date(&t.Date)
		if a == nil || d == nil || len(out) == maxTranches {
			continue
		}
		out = append(out, types.PromiseTranche{Amount: *a, Date: *d})
	}
	if len(out) < 2 {
		return []types.PromiseTranche{}
	}
	return out
}

func text(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	return lo.ToPtr(truncateRunes(strings.TrimSpace(*s), maxFieldRunes))
}

func contact(c *modelContact) *types.ReplyContact {
	if c == nil {
		return nil
	}
	addr, err := mail.ParseAddress(strings.TrimSpace(c.Email))
	if err != nil {
		return nil
	}
	return &types.ReplyContact{
		Name: truncateRunes(strings.TrimSpace(c.Name), maxFieldRunes), Email: strings.ToLower(addr.Address),
		Role: truncateRunes(strings.TrimSpace(c.Role), maxFieldRunes), ReplacePrimary: c.ReplacePrimary,
	}
}
