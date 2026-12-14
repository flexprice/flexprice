package banktransaction

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/user"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// enableAutoApply turns auto-apply on for the suite's environment through the settings API.
func (s *PaymentMatchingSuite) enableAutoApply(ctx context.Context, value map[string]interface{}) {
	_, err := service.NewSettingsService(s.serviceParams).UpdateSettingByKey(ctx, types.SettingKeyBankTransactionAutoApply, &dto.UpdateSettingRequest{Value: value})
	s.Require().NoError(err)
}

// autoApplyCase edits a qualifying line and says whether auto-apply may confirm it at the min threshold.
type autoApplyCase struct {
	name  string
	edit  func(l *bankline.BankTransaction)
	min   string
	apply bool
}

// Every condition of the auto-apply rule, against a line that qualifies: an exact reference match paying Ember's
// invoice in full.
func (s *PaymentMatchingSuite) TestAutoApplyQualifyingRule() {
	ctx := s.GetContext()
	matching := s.matching.(*paymentMatchingService)
	purchase := s.invoice(ctx, "inv_MOCK-OD-47-1")
	purchase.Metadata = types.Metadata{"wallet_transaction_id": "wtx_purchase"}
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, purchase))
	base := func() *bankline.BankTransaction {
		return &bankline.BankTransaction{
			ID: "btxn_rule", Amount: decimal.NewFromInt(9065), Currency: "usd", ReconciliationStatus: types.BankTransactionStatusPending,
			Classification: lo.ToPtr(types.MatchClassificationExactMatch), SuggestedCustomerID: lo.ToPtr("cust_ember"),
			SuggestedSplit: split(0, pays("inv_MOCK-ND-45", 9065)),
			MatchEvidence:  &types.MatchEvidence{CustomerSource: string(customerSourceReference), RuleFired: types.MatchRuleReference, Confidence: lo.ToPtr(decimal.RequireFromString("0.95"))},
		}
	}
	aliasReference := func(narration string) func(l *bankline.BankTransaction) {
		return func(l *bankline.BankTransaction) {
			l.Classification, l.Narration = lo.ToPtr(types.MatchClassificationLikelyMatch), lo.ToPtr(narration)
			l.MatchEvidence.CustomerSource = string(customerSourceAlias)
		}
	}
	tests := []autoApplyCase{
		{"an exact reference match", func(*bankline.BankTransaction) {}, "0.90", true},
		{"several invoices by reference adding up", func(l *bankline.BankTransaction) {
			l.Classification, l.SuggestedCustomerID = lo.ToPtr(types.MatchClassificationMultipleInvoices), lo.ToPtr("cust_iris")
			l.Amount, l.SuggestedSplit = decimal.NewFromInt(13657), split(0, pays("inv_MOCK-OD-44-2", 6693), pays("inv_MOCK-OD-44-3", 6964))
		}, "0.90", true},
		{"a learned alias and an exact amount, at exactly the threshold", func(l *bankline.BankTransaction) {
			l.Classification, l.MatchEvidence.RuleFired = lo.ToPtr(types.MatchClassificationLikelyMatch), types.MatchRuleAlias
			l.MatchEvidence.CustomerSource, l.MatchEvidence.Confidence = string(customerSourceAlias), lo.ToPtr(decimal.RequireFromString("0.90"))
		}, "0.90", true},
		{"a learned alias paying an invoice its narration names", aliasReference("NEFT CR EMBER FOODS MOCK-ND-45"), "0.90", true},
		{"a learned alias paying an invoice only the AI read", aliasReference("NEFT CR EMBER FOODS"), "0.90", false},
		{"a learned alias paying an invoice named by digits only", aliasReference("NEFT CR EMBER FOODS 45"), "0.90", false},
		{"a confidence just under the threshold", func(l *bankline.BankTransaction) {
			l.MatchEvidence.Confidence = lo.ToPtr(decimal.RequireFromString("0.89"))
		}, "0.90", false},
		{"a higher threshold than the rule's confidence", func(*bankline.BankTransaction) {}, "0.96", false},
		{"a likely match from digits only", func(l *bankline.BankTransaction) {
			l.Classification = lo.ToPtr(types.MatchClassificationLikelyMatch)
		}, "0.90", false},
		{"a likely match from a payer name", func(l *bankline.BankTransaction) {
			l.Classification, l.MatchEvidence.RuleFired = lo.ToPtr(types.MatchClassificationLikelyMatch), types.MatchRuleAmount
		}, "0.0", false},
		{"a customer the AI chose", func(l *bankline.BankTransaction) { l.MatchEvidence.CustomerSource = string(customerSourceAI) }, "0.90", false},
		{"no customer", func(l *bankline.BankTransaction) { l.SuggestedCustomerID = nil }, "0.90", false},
		{"a write-off", func(l *bankline.BankTransaction) {
			l.Amount, l.SuggestedSplit = decimal.NewFromInt(9100), split(35, pays("inv_MOCK-ND-45", 9065))
		}, "0.90", false},
		{"a split not adding up to the line", func(l *bankline.BankTransaction) { l.Amount = decimal.NewFromInt(9000) }, "0.90", false},
		{"an invoice owing more than the line pays it", func(l *bankline.BankTransaction) {
			l.Amount, l.SuggestedSplit = decimal.NewFromInt(5000), split(0, pays("inv_MOCK-ND-45", 5000))
		}, "0.90", false},
		{"an invoice in another currency", func(l *bankline.BankTransaction) { l.Currency = "eur" }, "0.90", false},
		{"an invoice of another customer", func(l *bankline.BankTransaction) { l.SuggestedCustomerID = lo.ToPtr("cust_granite") }, "0.90", false},
		{"an invoice for purchased credit", func(l *bankline.BankTransaction) {
			l.SuggestedCustomerID, l.Amount, l.SuggestedSplit = lo.ToPtr("cust_oak"), decimal.NewFromInt(7035), split(0, pays("inv_MOCK-OD-47-1", 7035))
		}, "0.90", false},
		{"a customer a person chose", func(l *bankline.BankTransaction) { l.CustomerID = lo.ToPtr("cust_ember") }, "0.90", false},
		{"a split a person saved", func(l *bankline.BankTransaction) { l.Split = split(0, pays("inv_MOCK-ND-45", 9065)) }, "0.90", false},
		{"a line no longer pending", func(l *bankline.BankTransaction) { l.ReconciliationStatus = types.BankTransactionStatusIgnored }, "0.90", false},
	}
	for _, classification := range []types.MatchClassification{
		types.MatchClassificationPartialPayment, types.MatchClassificationOverpayment, types.MatchClassificationAmbiguousMatch,
		types.MatchClassificationDoublePayment, types.MatchClassificationDuplicateSuspect, types.MatchClassificationNotCustomerPayment,
		types.MatchClassificationCustomerUnclear, types.MatchClassificationUnknownCustomer, types.MatchClassificationNoMatchingInvoice,
		types.MatchClassificationCurrencyMismatch,
	} {
		tests = append(tests, autoApplyCase{"never " + string(classification), func(l *bankline.BankTransaction) { l.Classification = &classification }, "0.0", false})
	}
	for _, tt := range tests {
		line := base()
		tt.edit(line)
		ok, err := matching.qualifiesForAutoApply(ctx, line, decimal.RequireFromString(tt.min))
		s.Require().NoError(err, tt.name)
		s.Equal(tt.apply, ok, tt.name)
	}
}

// With auto-apply on, an import confirms its certain lines through the person's path, as the system; with it off
// nothing changes. The summary counts both kinds and what is left.
func (s *PaymentMatchingSuite) TestAutoApplyConfirmsCertainLinesOnImport() {
	ctx := s.GetContext()

	s.Run("off by default: nothing is confirmed", func() {
		s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
		s.Empty(s.payments(ctx))
		s.GetStores().BankTransactionRepo.(interface{ Clear() }).Clear()
	})

	s.enableAutoApply(ctx, map[string]interface{}{"enabled": true})
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)

	for payer, want := range map[string]bool{
		"EMBER FOODS": true, "IRIS ENERGY LLC": true, "COBALT ANALYTICS": true, "DELTA FREIGHT": true,
		"JUNIPER ENERGY PVT LTD": false, "NIMBUS LOGISTICS": false, "GRANITE SYSTEMS INC": false, "DELTA FOODS": false,
		"COBALT ANALYTICS #2": false, "HOOLI INC": false,
	} {
		line := s.line(ctx, got[payer].ID)
		if !want {
			s.Equal(types.BankTransactionStatusPending, line.ReconciliationStatus, payer)
			continue
		}
		s.Equal(types.BankTransactionStatusConfirmed, line.ReconciliationStatus, payer)
		s.Equal(types.ActorIDBankAutoApply, lo.FromPtr(line.ConfirmedBy), payer)
		s.Equal(types.ActorIDBankAutoApply, line.UpdatedBy, payer)
		s.True(line.Evidence().AutoApplied, payer)
	}
	ember := got["EMBER FOODS"].ID
	s.True(s.invoice(ctx, "inv_MOCK-ND-45").AmountRemaining.IsZero(), "the invoice is paid through the person's path")
	emberPayments := lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == ember })
	s.Require().Len(emberPayments, 1)
	s.Equal(types.ActorIDBankAutoApply, emberPayments[0].CreatedBy, "the payment is the system's, not the uploader's")

	s.Run("the transactions list says the system matched it", func() {
		list, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Include: types.TransactionListIncludeSummary})
		s.Require().NoError(err)
		confirmedBy := lo.SliceToMap(list.Items, func(t *dto.TransactionResponse) (string, string) {
			return t.BankTransaction.ID, lo.FromPtr(t.BankTransaction.ConfirmedBy)
		})
		s.Equal(types.ActorIDBankAutoApply, confirmedBy[ember])

		_, err = s.matching.Confirm(ctx, got["GRANITE SYSTEMS INC"].ID, dto.ConfirmBankTransactionRequest{})
		s.Require().NoError(err)
		list, err = s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Include: types.TransactionListIncludeSummary})
		s.Require().NoError(err)
		usd := list.Summary.AutoMatch["usd"]
		s.Require().NotNil(usd)
		autoAmount := decimal.NewFromInt(9065 + 13657 + 6551 + 30000)
		s.Equal(4, usd.AutoApplied.Count)
		s.True(autoAmount.Equal(usd.AutoApplied.Amount), "auto-applied %s", usd.AutoApplied.Amount)
		s.Equal(1, usd.ConfirmedByPerson.Count)
		s.True(decimal.NewFromInt(5000).Equal(usd.ConfirmedByPerson.Amount))
		s.Equal(usd.CustomerPayments.Count, usd.AutoApplied.Count+usd.ConfirmedByPerson.Count+usd.Pending.Count, "every customer payment is in one of the three")
		s.True(usd.CustomerPayments.Amount.Equal(usd.AutoApplied.Amount.Add(usd.ConfirmedByPerson.Amount).Add(usd.Pending.Amount)))

		_, err = s.matching.Ignore(ctx, got["HOOLI INC"].ID, dto.BankTransactionReasonRequest{Reason: "payout"})
		s.Require().NoError(err)
		after, err := s.matching.ListTransactions(ctx, &types.TransactionFilter{QueryFilter: types.NewNoLimitQueryFilter(), Include: types.TransactionListIncludeSummary})
		s.Require().NoError(err)
		s.Equal(usd.CustomerPayments.Count-1, after.Summary.AutoMatch["usd"].CustomerPayments.Count, "an ignored line is not a customer payment")
	})

	s.Run("undoing an auto-applied line works as for a person's", func() {
		reopened, err := s.matching.Reopen(ctx, ember, dto.BankTransactionReasonRequest{Reason: "wrong"})
		s.Require().NoError(err)
		s.Equal(types.BankTransactionStatusPending, reopened.ReconciliationStatus)
		s.True(decimal.NewFromInt(9065).Equal(s.invoice(ctx, "inv_MOCK-ND-45").AmountRemaining))
		for _, p := range lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return lo.FromPtr(p.BankTransactionID) == ember }) {
			s.Equal(types.PaymentStatusVoided, p.PaymentStatus)
		}
	})
}

// Two EXACT_MATCH lines for one invoice: the first pays it; the second, judged again under its lock, is skipped.
func (s *PaymentMatchingSuite) TestAutoApplyNeverPaysAnInvoiceTwice() {
	ctx := s.GetContext()
	csv := "Date,Narration,Txn ID,Credit,Currency\n" +
		"2026-11-20,NEFT CR EMBER FOODS MOCK-ND-45,TXN-E-1,9065.00,USD\n" +
		"2026-11-21,NEFT CR EMBER FOODS MOCK-ND-46,TXN-E-2,9065.00,USD\n"
	done := s.importData(ctx, "twice.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Twice Bank"})
	first, second := s.line(ctx, done.Rows[0].BankTransactionID), s.line(ctx, done.Rows[1].BankTransactionID)
	s.Require().Equal(types.MatchClassificationExactMatch, lo.FromPtr(first.Classification))

	// Both lines now suggest the same invoice, as two runs could have left them.
	second.Classification, second.SuggestedCustomerID = first.Classification, first.SuggestedCustomerID
	second.SuggestedSplit, second.MatchEvidence = first.SuggestedSplit, first.MatchEvidence
	s.Require().NoError(s.GetStores().BankTransactionRepo.SaveSuggestion(ctx, second))

	s.enableAutoApply(ctx, map[string]interface{}{"enabled": true})
	s.matching.(*paymentMatchingService).autoApply(ctx, []string{first.ID, second.ID})

	s.Equal(types.BankTransactionStatusConfirmed, s.line(ctx, first.ID).ReconciliationStatus)
	left := s.line(ctx, second.ID)
	s.Equal(types.BankTransactionStatusPending, left.ReconciliationStatus)
	s.Empty(left.Evidence().AutoApplyError, "skipped, not failed")
	paid := lo.Filter(s.payments(ctx), func(p *payment.Payment, _ int) bool { return p.DestinationID == "inv_MOCK-ND-45" })
	s.Len(paid, 1, "one payment for the invoice")
}

// A retried ClassifyBankStatement activity classifies the file's lines again; auto-apply confirms a line only once.
func (s *PaymentMatchingSuite) TestARetriedStatementClassificationConfirmsOnce() {
	ctx := s.GetContext()
	temporal := newFakeTemporal().use(s)
	s.enableAutoApply(ctx, map[string]interface{}{"enabled": true})
	csv := "Date,Narration,Txn ID,Credit,Currency\n2026-11-20,NEFT CR EMBER FOODS MOCK-ND-45,TXN-Y-1,9065.00,USD\n"
	done := s.importData(ctx, "retry.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Retry Bank"})
	id := done.Rows[0].BankTransactionID
	s.Require().NoError(temporal.finish(ctx, s.matching))
	confirmed := s.line(ctx, id)
	s.Require().Equal(types.BankTransactionStatusConfirmed, confirmed.ReconciliationStatus)
	payments := len(s.payments(ctx))

	// Temporal retries the activity after it confirmed the line, e.g. when its completion was lost.
	s.Require().NoError(s.matching.ClassifyStatement(ctx, done.ContentSHA256, temporal.input(ctx, done.ContentSHA256).StartedAt))
	s.Len(s.payments(ctx), payments, "no second payment")
	s.True(confirmed.ConfirmedAt.Equal(*s.line(ctx, id).ConfirmedAt), "confirmed once")
}

// Auto-apply also runs after a reclassify and after Resume, not only after an import.
func (s *PaymentMatchingSuite) TestAutoApplyAfterReclassifyAndResume() {
	ctx := s.GetContext()
	csv := "Date,Narration,Txn ID,Credit,Currency\n" +
		"2026-11-20,NEFT CR EMBER FOODS MOCK-ND-45,TXN-R-1,9065.00,USD\n" +
		"2026-11-21,ACH CREDIT COBALT ANALYTICS MOCK-CH-3-2,TXN-R-2,6551.00,USD\n"
	done := s.importData(ctx, "later.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Later Bank"})
	ember, cobalt := done.Rows[0].BankTransactionID, done.Rows[1].BankTransactionID
	s.Require().Equal(types.BankTransactionStatusPending, s.line(ctx, ember).ReconciliationStatus, "auto-apply is off at import")
	s.enableAutoApply(ctx, map[string]interface{}{"enabled": true})

	s.Run("a rematch of the customer confirms its certain line", func() {
		s.Require().NoError(s.matching.RematchCustomers(ctx, []string{"cust_ember"}))
		line := s.line(ctx, ember)
		s.Equal(types.BankTransactionStatusConfirmed, line.ReconciliationStatus)
		s.Equal(types.ActorIDBankAutoApply, lo.FromPtr(line.ConfirmedBy))
	})

	s.Run("Resume confirms a certain line it re-runs", func() {
		line := s.line(ctx, cobalt)
		s.Require().Equal(types.BankTransactionStatusPending, line.ReconciliationStatus)
		s.Require().Equal(types.MatchClassificationExactMatch, lo.FromPtr(line.Classification))
		line.ClassificationVersion = lo.ToPtr("v0")
		s.Require().NoError(s.GetStores().BankTransactionRepo.SaveSuggestion(ctx, line))
		_, err := s.imports.Resume(ctx, done.ContentSHA256)
		s.Require().NoError(err)
		s.Equal(types.BankTransactionStatusConfirmed, s.line(ctx, cobalt).ReconciliationStatus)
	})
}

// A qualifying line auto-apply cannot confirm stays PENDING with the reason; the import still succeeds.
func (s *PaymentMatchingSuite) TestAutoApplyFailureLeavesTheLineForAPerson() {
	ctx := s.GetContext()
	s.enableAutoApply(ctx, map[string]interface{}{"enabled": true})
	params := s.serviceParams
	params.PaymentRepo = failingPayments{s.GetStores().PaymentRepo}
	imports := NewPaymentImportService(params, NewPaymentMatchingService(params, nil))
	csv := "Date,Narration,Txn ID,Credit,Currency\n2026-11-20,NEFT CR EMBER FOODS MOCK-ND-45,TXN-F-1,9065.00,USD\n"
	done, err := imports.Commit(ctx, upload("fail.csv", []byte(csv), dto.PaymentImportRequest{BankAccountLabel: "Fail Bank"}))
	s.Require().NoError(err, "auto-apply never fails the import")
	line := s.line(ctx, done.Rows[0].BankTransactionID)
	s.Equal(types.BankTransactionStatusPending, line.ReconciliationStatus)
	s.Equal(types.MatchClassificationExactMatch, lo.FromPtr(line.Classification))
	s.Equal(autoApplyFailedReason, line.Evidence().AutoApplyError, "a fixed reason, never the error's own text")
	s.False(line.Evidence().AutoApplied)

	_, err = s.matching.Confirm(ctx, line.ID, dto.ConfirmBankTransactionRequest{})
	s.Require().NoError(err)
	confirmed := s.line(ctx, line.ID)
	s.Empty(confirmed.Evidence().AutoApplyError, "a person's confirmation clears the failure note")
	s.False(confirmed.Evidence().AutoApplied)
}

// failingPayments refuses to write a payment.
type failingPayments struct{ payment.Repository }

func (failingPayments) Create(context.Context, *payment.Payment) error {
	return errors.New("payments are down")
}

// Switching auto-apply on is forward-only; the lines already waiting are offered through confirm-batch with
// auto_apply (dry_run first to count them), and the synchronous classify auto-applies like its background pass.
func (s *PaymentMatchingSuite) TestAutoApplyExistingLines() {
	ctx := s.GetContext()
	s.importStatement(ctx, "acme-sandbox-statement-nov-1.csv")
	got := s.classifications(ctx)
	s.Empty(s.payments(ctx), "auto-apply is off at import")
	qualifying := []string{"EMBER FOODS", "IRIS ENERGY LLC", "COBALT ANALYTICS", "DELTA FREIGHT"}

	s.Run("a dry run counts the lines auto-apply would confirm and confirms nothing", func() {
		resp, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{AutoApply: true, DryRun: true})
		s.Require().NoError(err)
		s.Equal(4, resp.WouldConfirm)
		s.Equal(0, resp.Confirmed)
		s.Require().Len(resp.ByCurrency, 1)
		s.Equal("usd", resp.ByCurrency[0].Currency)
		s.Equal(4, resp.ByCurrency[0].Count)
		s.True(decimal.NewFromInt(9065+13657+6551+30000).Equal(resp.ByCurrency[0].Amount), "amount %s", resp.ByCurrency[0].Amount)
		s.ElementsMatch(lo.Map(qualifying, func(p string, _ int) string { return got[p].ID }),
			lo.Map(resp.Items, func(i *dto.ConfirmBatchItem, _ int) string { return i.ID }))
		s.Empty(s.payments(ctx))
	})

	s.Run("auto_apply with ids confirms only the qualifying ones, as the person", func() {
		resp, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{AutoApply: true, IDs: []string{got["EMBER FOODS"].ID, got["JUNIPER ENERGY PVT LTD"].ID}})
		s.Require().NoError(err)
		s.Equal(1, resp.Confirmed)
		s.Equal(1, resp.Skipped)
		ember := s.line(ctx, got["EMBER FOODS"].ID)
		s.Equal(types.BankTransactionStatusConfirmed, ember.ReconciliationStatus)
		s.Equal(types.GetUserID(ctx), lo.FromPtr(ember.ConfirmedBy))
		s.Equal(types.BankTransactionStatusPending, s.line(ctx, got["JUNIPER ENERGY PVT LTD"].ID).ReconciliationStatus)
	})

	s.Run("the line names who confirmed or ignored it", func() {
		s.Require().NoError(s.GetStores().UserRepo.Create(ctx, &user.User{
			ID: types.GetUserID(ctx), Email: "dana@example.com", Type: types.UserTypeUser, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
		detail, err := s.matching.GetBankTransaction(ctx, got["EMBER FOODS"].ID)
		s.Require().NoError(err)
		s.Equal("dana@example.com", lo.FromPtr(detail.ConfirmedByName), "the email when the user has no name")

		_, err = s.matching.Ignore(ctx, got["HOOLI INC"].ID, dto.BankTransactionReasonRequest{Reason: "payout"})
		s.Require().NoError(err)
		ignored, err := s.matching.GetBankTransaction(ctx, got["HOOLI INC"].ID)
		s.Require().NoError(err)
		s.Require().NotNil(ignored.Ignore)
		s.Equal("dana@example.com", ignored.Ignore.ByName)
	})

	s.enableAutoApply(ctx, map[string]interface{}{"enabled": true})

	s.Run("switching the setting on confirms nothing by itself", func() {
		s.Equal(types.BankTransactionStatusPending, s.line(ctx, got["IRIS ENERGY LLC"].ID).ReconciliationStatus)
	})

	s.Run("a classification auto-applies the lines it classifies", func() {
		err := s.matching.(*paymentMatchingService).classify(ctx, classifyScope{lineIDs: []string{got["IRIS ENERGY LLC"].ID}, autoApply: true})
		s.Require().NoError(err)
		iris := s.line(ctx, got["IRIS ENERGY LLC"].ID)
		s.Equal(types.BankTransactionStatusConfirmed, iris.ReconciliationStatus)
		s.Equal(types.ActorIDBankAutoApply, lo.FromPtr(iris.ConfirmedBy))
		detail, err := s.matching.GetBankTransaction(ctx, got["IRIS ENERGY LLC"].ID)
		s.Require().NoError(err)
		s.Equal("Bank auto-apply", lo.FromPtr(detail.ConfirmedByName))
	})

	s.Run("auto_apply without ids confirms the rest that qualify", func() {
		resp, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{AutoApply: true})
		s.Require().NoError(err)
		s.Equal(2, resp.Confirmed)
		for _, payer := range []string{"COBALT ANALYTICS", "DELTA FREIGHT"} {
			s.Equal(types.BankTransactionStatusConfirmed, s.line(ctx, got[payer].ID).ReconciliationStatus, payer)
		}
		again, err := s.matching.ConfirmBatch(ctx, dto.ConfirmBatchRequest{AutoApply: true, DryRun: true})
		s.Require().NoError(err)
		s.Equal(0, again.WouldConfirm)
		s.NotNil(again.ByCurrency, "an empty dry run lists no currencies, not null")
	})
}
