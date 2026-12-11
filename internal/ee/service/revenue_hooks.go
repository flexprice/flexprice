package service

import (
	"context"
	"fmt"
	"time"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// notifyInvoiceFinalized emits the finalized webhook and kicks the revenue-facts
// FINAL flip. Finalization paths call this, never the two pieces separately.
func notifyInvoiceFinalized(ctx context.Context, params ServiceParams, invoiceID, customerID string) {
	publishInvoiceWebhook(ctx, params, types.WebhookEventInvoiceUpdateFinalized, invoiceID)
	asyncRevenueFactsUpdate(ctx, params, "final flip", invoiceID,
		func(ctx context.Context, rs interfaces.RevenueService) error {
			return rs.FinalizeSubscriptionPeriod(ctx, invoiceID)
		})
	postInvoiceJournal(ctx, params, invoiceID)
	rematchBankTransactions(ctx, params, customerID)
}

// notifyInvoiceVoided is the void-side twin of notifyInvoiceFinalized.
func notifyInvoiceVoided(ctx context.Context, params ServiceParams, invoiceID, customerID string) {
	publishInvoiceWebhook(ctx, params, types.WebhookEventInvoiceUpdateVoided, invoiceID)
	asyncRevenueFactsUpdate(ctx, params, "revert", invoiceID,
		func(ctx context.Context, rs interfaces.RevenueService) error {
			return rs.RevertInvoiceFacts(ctx, invoiceID)
		})
	postInvoiceJournal(ctx, params, invoiceID)
	rematchBankTransactions(ctx, params, customerID)
}

// rematchBankTransactions asks the environment's rematch workflow to match the customer's pending bank lines again,
// after the commit and off the request path; best effort. A finalize or void with no line the rematch could change
// starts nothing.
func rematchBankTransactions(ctx context.Context, params ServiceParams, customerID string) {
	if customerID == "" || params.BankTransactionRepo == nil {
		return
	}
	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))

	start := func() {
		temporalSvc := temporalservice.GetGlobalTemporalService()
		if temporalSvc == nil {
			return
		}
		needed, err := rematchNeeded(detached, params, customerID)
		if err != nil {
			params.Logger.Error(detached, "failed to check for bank transactions to rematch", "error", err, "customer_id", customerID)
			return
		}
		if !needed {
			return
		}

		asyncCtx, cancel := context.WithTimeout(detached, 30*time.Second)
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					params.Logger.Error(asyncCtx, "panic while requesting a bank transaction rematch",
						"error", fmt.Sprintf("%v", r),
						"customer_id", customerID)
				}
			}()

			if err := signalBankTransactionRematch(asyncCtx, temporalSvc, customerID); err != nil {
				params.Logger.Error(asyncCtx, "failed to request a bank transaction rematch",
					"error", err,
					"customer_id", customerID)
			}
		}()
	}

	if !types.RegisterPostCommit(ctx, start) {
		start()
	}
}

// rematchNeeded reports a PENDING bank line a rematch for the customer could change: one whose customer (chosen or
// suggested) is this customer, or that has none yet. One indexed row at most is read.
func rematchNeeded(ctx context.Context, params ServiceParams, customerID string) (bool, error) {
	filter := &types.BankTransactionFilter{
		QueryFilter:            types.NewDefaultQueryFilter(),
		ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
		CustomerOrUnresolved:   customerID,
	}
	filter.Limit = lo.ToPtr(1)
	pending, err := params.BankTransactionRepo.List(ctx, filter)
	if err != nil {
		return false, err
	}
	return len(pending) > 0, nil
}

// signalBankTransactionRematch signals the customer to the environment's rematch workflow, starting it when none is
// open.
func signalBankTransactionRematch(ctx context.Context, temporalSvc temporalservice.TemporalService, customerID string) error {
	in := models.BankTransactionRematchWorkflowInput{TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx)}
	_, err := temporalSvc.SignalWithStartWorkflow(ctx, models.BankTransactionRematchSignal, customerID, models.StartWorkflowOptions{
		ID:        in.WorkflowID(),
		TaskQueue: types.TemporalBankTransactionRematchWorkflow.TaskQueueName(),
	}, types.TemporalBankTransactionRematchWorkflow, in)
	return err
}

// postInvoiceJournal posts the invoice's journal entries after commit.
func postInvoiceJournal(ctx context.Context, params ServiceParams, invoiceID string) {
	asyncRevRecUpdate(ctx, params, "invoice journal", invoiceID, func(ctx context.Context) error {
		inv, err := params.InvoiceRepo.Get(ctx, invoiceID)
		if err != nil {
			return err
		}
		// The subscription sync runs concurrently and may not have created the lines' POBs yet.
		var c *domainContract.Contract
		subscriptionID := lo.FromPtr(inv.SubscriptionID)
		if subscriptionID != "" {
			if c, err = syncSubscriptionRevRec(ctx, params, subscriptionID); err != nil {
				return err
			}
		}
		if err := params.BillingJournalService.PostInvoice(ctx, inv); err != nil {
			return err
		}
		switch {
		case c != nil:
			return startRecognition(ctx, models.RevenueRecognitionInput{ContractID: c.ID()})
		case c == nil && subscriptionID != "":
			// A standalone subscription's invoices are recognized by a run over their customer.
			return startRecognition(ctx, models.RevenueRecognitionInput{CustomerID: inv.CustomerID})
		}
		return nil
	})
}

// PostPaymentJournal posts the payment's journal entries after commit.
func PostPaymentJournal(ctx context.Context, params ServiceParams, paymentID string) {
	asyncRevRecUpdate(ctx, params, "payment journal", paymentID, func(ctx context.Context) error {
		p, err := params.PaymentRepo.Get(ctx, paymentID)
		if err != nil {
			return err
		}
		return params.BillingJournalService.PostPayment(ctx, p)
	})
}

// postRefundJournal posts the refund's journal entry after commit.
func postRefundJournal(ctx context.Context, params ServiceParams, refundID string) {
	asyncRevRecUpdate(ctx, params, "refund journal", refundID, func(ctx context.Context) error {
		r, err := params.RefundRepo.Get(ctx, refundID)
		if err != nil {
			return err
		}
		return params.BillingJournalService.PostRefund(ctx, r)
	})
}

// postCreditNoteJournal posts the credit note's journal entries after commit.
func postCreditNoteJournal(ctx context.Context, params ServiceParams, creditNoteID string) {
	asyncRevRecUpdate(ctx, params, "credit note journal", creditNoteID, func(ctx context.Context) error {
		cn, err := params.CreditNoteRepo.Get(ctx, creditNoteID)
		if err != nil {
			return err
		}
		return params.BillingJournalService.PostCreditNote(ctx, cn)
	})
}

// asyncRevenueFactsUpdate runs one revenue_facts update detached from the
// caller: an invoice operation must never wait on the shadow path or fail with
// it. Delivery is best-effort — every operation is idempotent, and a lost run
// shows up as a gap the rollup and drift sweep repair.
func asyncRevenueFactsUpdate(ctx context.Context, params ServiceParams, op, invoiceID string, run func(context.Context, interfaces.RevenueService) error) {
	if params.RevenueFacts == nil {
		// Not wired in this deployment/test context.
		return
	}

	// Keep the tenant scope, drop the caller's transaction: sharing its
	// connection past the commit corrupts that connection for everyone.
	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))

	start := func() {
		asyncCtx, cancel := context.WithTimeout(detached, time.Minute)
		go func() {
			defer cancel()
			// A panic in the shadow path must never crash the process.
			defer func() {
				if r := recover(); r != nil {
					params.Logger.Error(asyncCtx, "panic in revenue facts "+op,
						"error", fmt.Sprintf("%v", r),
						"invoice_id", invoiceID)
				}
			}()

			if err := run(asyncCtx, params.RevenueFacts); err != nil {
				params.Logger.Error(asyncCtx, "revenue facts "+op+" failed",
					"error", err,
					"invoice_id", invoiceID)
			}
		}()
	}

	// The update reads the invoice this transaction is still writing, so wait
	// for the commit to publish it rather than racing ahead of it.
	if !types.RegisterPostCommit(ctx, start) {
		start()
	}
}

// NotifySubscriptionChanged syncs the subscription's revenue recognition records after the caller commits.
// Every subscription lifecycle site calls this one helper.
func NotifySubscriptionChanged(ctx context.Context, params ServiceParams, subscriptionID string) {
	asyncRevRecUpdate(ctx, params, "subscription sync", subscriptionID, func(ctx context.Context) error {
		_, err := syncSubscriptionRevRec(ctx, params, subscriptionID)
		return err
	})
}

// recognitionDelay holds a run after an invoice posts, so the other invoices of the same billing run,
// a backdated activation's catch-up say, post first and one run recognizes them all.
const recognitionDelay = 10 * time.Second

// startRecognition starts a recognition run for the contract or customer in `in` after recognitionDelay; a run already
// waiting or running for it is reused, and the daily run picks up an invoice that posted while one was running.
func startRecognition(ctx context.Context, in models.RevenueRecognitionInput) error {
	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		return nil
	}
	in.TenantID, in.EnvironmentID = types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	_, err := temporalSvc.StartWorkflow(ctx, models.StartWorkflowOptions{
		ID:         in.RunWorkflowID(),
		TaskQueue:  types.TemporalRevenueRecognitionWorkflow.TaskQueueName(),
		StartDelay: recognitionDelay,
	}, types.TemporalRevenueRecognitionWorkflow, in)
	return err
}

// syncSubscriptionRevRec updates the subscription's contract and POBs, if it has a contract, and returns the contract;
// safe to run concurrently.
func syncSubscriptionRevRec(ctx context.Context, params ServiceParams, subscriptionID string) (*domainContract.Contract, error) {
	sub, _, err := params.SubRepo.GetWithLineItems(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	c, err := params.ContractService.SyncForSubscription(ctx, sub)
	if err != nil || c == nil {
		return nil, err
	}

	if _, err := params.POBService.SyncForContract(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// notifySubscriptionArchived archives the revenue recognition records of an abandoned draft subscription.
func notifySubscriptionArchived(ctx context.Context, params ServiceParams, subscriptionID string) {
	asyncRevRecUpdate(ctx, params, "subscription archive", subscriptionID, func(ctx context.Context) error {
		return params.ContractService.ArchiveForSubscription(ctx, subscriptionID)
	})
}

// asyncRevRecUpdate runs one revenue recognition write detached from the caller, after
// it commits, and only if revenue recognition is enabled for the tenant and environment.
func asyncRevRecUpdate(ctx context.Context, params ServiceParams, op, entityID string, run func(context.Context) error) {
	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))

	start := func() {
		asyncCtx, cancel := context.WithTimeout(detached, time.Minute)
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					params.Logger.Error(asyncCtx, "panic in revenue recognition "+op,
						"error", fmt.Sprintf("%v", r),
						"entity_id", entityID)
				}
			}()

			enabled, err := revRecEnabled(asyncCtx, params)
			if err == nil && enabled {
				err = run(asyncCtx)
			}
			if err != nil {
				params.Logger.Error(asyncCtx, "revenue recognition "+op+" failed",
					"error", err,
					"entity_id", entityID)
			}
		}()
	}

	if !types.RegisterPostCommit(ctx, start) {
		start()
	}
}

func revRecEnabled(ctx context.Context, params ServiceParams) (bool, error) {
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return false, nil
	}

	setting, err := params.SettingsRepo.GetByKey(ctx, types.SettingKeyRevenueRecognitionConfig)
	if err != nil {
		if ierr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	cfg, err := utils.ToStruct[types.RevenueRecognitionConfig](setting.Value)
	if err != nil {
		return false, err
	}
	return cfg.Enabled, nil
}
