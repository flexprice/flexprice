package collections

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"strings"

	"github.com/samber/lo"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
)

// dunningTemporal is the Temporal client Dunning runs use; tests replace it.
var dunningTemporal = temporalservice.GetGlobalTemporalService

// customerTagsKey is the customer metadata entry whose comma-separated values are the customer's tags.
const customerTagsKey = "tags"

// StartRun matches an overdue invoice to the first Playbook it fits and starts its Dunning run. An invoice that is
// paid, not overdue, or already has a run is left alone, so a redelivered invoice.overdue starts nothing.
func (s *dunningService) StartRun(ctx context.Context, invoiceID string) error {
	enabled, err := service.NewSettingsService(s.ServiceParams).IsFeatureEnabled(ctx, types.FeatureFlagDunning)
	if err != nil || !enabled {
		return err
	}

	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}
	if inv.OverdueAt == nil || !inv.StillOwed() {
		return nil
	}
	c, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		return err
	}

	candidates, err := NewPlaybookService(s.ServiceParams).ActivePlaybooks(ctx)
	if err != nil {
		return err
	}
	match, ok, err := playbook.MatchPlaybook(candidates, s.dunningSubject(ctx, inv, c))
	if err != nil {
		return err
	}
	if !ok {
		s.Logger.Info(ctx, "no Playbook matches the overdue invoice", "invoice_id", inv.ID)
		return nil
	}

	run, err := s.dunningRun(ctx, inv.ID, match)
	if err != nil || run.RunStatus != types.WorkflowRunStatusRunning {
		return err
	}
	return s.startDunningWorkflow(ctx, run, match, inv, c)
}

// dunningSubject is what a Playbook's conditions can read about the invoice and its customer.
func (s *dunningService) dunningSubject(ctx context.Context, inv *invoice.Invoice, c *customer.Customer) playbook.Subject {
	paymentMethod := ""
	if inv.SubscriptionID != nil {
		sub, err := s.SubRepo.Get(ctx, *inv.SubscriptionID)
		if err != nil {
			s.Logger.Info(ctx, "Playbook match without the subscription's collection method", "invoice_id", inv.ID, "error", err)
		} else {
			paymentMethod = string(sub.CollectionMethod)
		}
	}
	return playbookSubject(inv, c, paymentMethod)
}

// playbookSubject is the facts a Playbook matches on; the payment method is the subscription's collection method.
func playbookSubject(inv *invoice.Invoice, c *customer.Customer, paymentMethod string) playbook.Subject {
	return playbook.NewSubject(inv.AmountDue, inv.Currency, paymentMethod, customerTags(c.Metadata), c.Metadata, lo.FromPtr(c.BillingEntityID))
}

// customerTags reads the customer's tags from its metadata, comma-separated.
func customerTags(metadata map[string]string) []string {
	tags := []string{}
	for _, tag := range strings.Split(metadata[customerTagsKey], ",") {
		if tag = strings.TrimSpace(tag); tag != "" {
			tags = append(tags, tag)
		}
	}
	return tags
}

// dunningRun returns the invoice's run row for the matched Playbook, creating it on the first delivery.
func (s *dunningService) dunningRun(ctx context.Context, invoiceID string, match playbook.Candidate) (*workflow.WorkflowRun, error) {
	key := "dunning:" + invoiceID
	existing, err := s.WorkflowRunRepo.GetByIdempotencyKey(ctx, match.PlaybookID, key)
	if err == nil || !ierr.IsNotFound(err) {
		return existing, err
	}

	input := map[string]any{"invoice_id": invoiceID}
	now := clock.Now()
	run := &workflow.WorkflowRun{
		ID:                          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WORKFLOW_RUN),
		WorkflowDefinitionID:        match.PlaybookID,
		WorkflowDefinitionVersionID: match.VersionID,
		IdempotencyKey:              key,
		Input:                       input,
		RunStatus:                   types.WorkflowRunStatusRunning,
		Output:                      types.WorkflowRunOutput{},
		TemporalWorkflowID:          models.DunningWorkflowID(types.GetEnvironmentID(ctx), invoiceID),
		StartedAt:                   &now,
		EnvironmentID:               types.GetEnvironmentID(ctx),
		BaseModel:                   types.GetDefaultBaseModel(ctx),
	}
	err = s.WorkflowRunRepo.Create(ctx, run)
	if ierr.IsAlreadyExists(err) {
		return s.WorkflowRunRepo.GetByIdempotencyKey(ctx, match.PlaybookID, key)
	}
	return run, err
}

// startDunningWorkflow starts the run's workflow; one already started by an earlier delivery counts as started.
func (s *dunningService) startDunningWorkflow(ctx context.Context, run *workflow.WorkflowRun, match playbook.Candidate, inv *invoice.Invoice, c *customer.Customer) error {
	tc := dunningTemporal()
	if tc == nil {
		return ierr.NewError("temporal service not initialized").Mark(ierr.ErrInternal)
	}

	options := models.StartWorkflowOptions{
		ID:                                       run.TemporalWorkflowID,
		TaskQueue:                                types.TemporalTaskQueueWorkflows.String(),
		WorkflowIDReusePolicy:                    enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}
	input := models.DunningWorkflowInput{
		DunningScope: models.DunningScope{
			TenantID:      types.GetTenantID(ctx),
			EnvironmentID: types.GetEnvironmentID(ctx),
			InvoiceID:     inv.ID,
			WorkflowRunID: run.ID,
		},
		PlaybookID:        match.PlaybookID,
		PlaybookVersionID: match.VersionID,
		Config:            match.Config,
		OverdueAt:         *inv.OverdueAt,
		CustomerTimezone:  c.Timezone,
	}

	_, err := tc.StartWorkflow(ctx, options, types.TemporalDunningWorkflow, input)
	if _, started := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); started {
		return nil
	}
	if err != nil {
		s.Logger.Error(ctx, "failed to start the Dunning run", "invoice_id", inv.ID, "workflow_run_id", run.ID, "error", err)
		return ierr.WithError(err).WithHint("Failed to start the Dunning run").Mark(ierr.ErrInternal)
	}
	s.Logger.Info(ctx, "started Dunning run", "invoice_id", inv.ID, "playbook_id", match.PlaybookID, "workflow_run_id", run.ID)
	return nil
}

// SignalPaymentReceived asks the invoice's run, if it has one, to re-read the invoice.
func (s *dunningService) SignalPaymentReceived(ctx context.Context, invoiceID string) error {
	return s.signal(ctx, invoiceID, models.DunningSignalPaymentReceived, models.PaymentReceivedSignal{})
}

// SignalInvoiceVoided ends the invoice's run, if it has one.
func (s *dunningService) SignalInvoiceVoided(ctx context.Context, invoiceID string) error {
	return s.signal(ctx, invoiceID, models.DunningSignalInvoiceVoided, models.InvoiceVoidedSignal{})
}

func (s *dunningService) signal(ctx context.Context, invoiceID, name string, arg any) error {
	tc := dunningTemporal()
	if tc == nil {
		return nil
	}
	err := tc.SignalWorkflow(ctx, models.DunningWorkflowID(types.GetEnvironmentID(ctx), invoiceID), "", name, arg)
	if noDunningRun(err) {
		return nil
	}
	return err
}

// DecideStep passes a person's decision on the run's staged step to the run.
func (s *dunningService) DecideStep(ctx context.Context, invoiceID string, u models.StepDecisionUpdate) (*models.DunningStateView, error) {
	var out models.DunningStateView
	if err := s.update(ctx, invoiceID, models.DunningUpdateStepDecision, u, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *dunningService) RecordPromise(ctx context.Context, invoiceID string, req *dto.RecordPromiseRequest) (*dto.RecordPromiseResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if _, err := s.InvoiceRepo.Get(ctx, invoiceID); err != nil {
		return nil, err
	}

	var out models.RecordPromiseResult
	if err := s.update(ctx, invoiceID, models.DunningUpdateRecordPromise, models.RecordPromiseUpdate{PromiseInput: req.ToPromiseInput()}, &out); err != nil {
		return nil, err
	}
	return &dto.RecordPromiseResponse{
		Decision: out.Decision,
		Dunning:  invoiceDunningResponse(out.State),
	}, nil
}

func (s *dunningService) GetInvoiceDunning(ctx context.Context, invoiceID string) (*dto.InvoiceDunningResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if _, err := s.InvoiceRepo.Get(ctx, invoiceID); err != nil {
		return nil, err
	}
	view, err := s.runState(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	resp := invoiceDunningResponse(*view)
	return &resp, nil
}

func invoiceDunningResponse(v models.DunningStateView) dto.InvoiceDunningResponse {
	return dto.InvoiceDunningResponse{
		InvoiceID:         v.InvoiceID,
		PlaybookID:        v.PlaybookID,
		PlaybookVersionID: v.PlaybookVersionID,
		Next:              v.Next,
		ActiveHoldUntil:   v.ActiveHoldUntil,
		PromisesUsed:      v.PromisesUsed,
		MaxPromises:       v.MaxPromises,
		Promises:          lo.CoalesceSliceOrEmpty(v.State.Promises),
		Pauses:            lo.CoalesceSliceOrEmpty(v.Pauses),
		PendingStep:       v.State.Pending,
		OverdueAt:         v.State.OverdueAt,
		LastSendAt:        v.State.LastSendAt,
		Done:              v.State.Done,
		Outcome:           v.State.Outcome,
	}
}

// runState queries the invoice's run as it is now.
func (s *dunningService) runState(ctx context.Context, invoiceID string) (*models.DunningStateView, error) {
	tc := dunningTemporal()
	if tc == nil {
		return nil, errNoDunningRun(invoiceID)
	}
	res, err := tc.QueryWorkflow(ctx, models.DunningWorkflowID(types.GetEnvironmentID(ctx), invoiceID), "", models.DunningQueryState)
	if noDunningRun(err) {
		return nil, errNoDunningRun(invoiceID)
	}
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the Dunning run").Mark(ierr.ErrInternal)
	}
	// The Temporal client decodes query results into plain JSON values; re-encode them into the view.
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the Dunning run").Mark(ierr.ErrInternal)
	}
	var view models.DunningStateView
	if err := json.Unmarshal(raw, &view); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to read the Dunning run").Mark(ierr.ErrInternal)
	}
	return &view, nil
}

// update sends an Update to the invoice's run. A run that rejects it, or has ended, is a validation error.
func (s *dunningService) update(ctx context.Context, invoiceID, name string, arg, out any) error {
	tc := dunningTemporal()
	if tc == nil {
		return errNoDunningRun(invoiceID)
	}
	err := tc.UpdateWorkflow(ctx, models.DunningWorkflowID(types.GetEnvironmentID(ctx), invoiceID), name, arg, out)
	if err == nil {
		return nil
	}
	if noDunningRun(err) {
		return errNoDunningRun(invoiceID)
	}
	if appErr, ok := stderrors.AsType[*temporal.ApplicationError](err); ok && appErr.Type() == models.DunningInvalidUpdateErrorType {
		return ierr.WithError(err).WithHint(appErr.Message()).Mark(ierr.ErrValidation)
	}
	return ierr.WithError(err).WithHint("Failed to update the Dunning run").Mark(ierr.ErrInternal)
}

// noDunningRun reports a Temporal error meaning the invoice has no running Dunning run.
func noDunningRun(err error) bool {
	_, notFound := stderrors.AsType[*serviceerror.NotFound](err)
	return notFound
}

func errNoDunningRun(invoiceID string) error {
	return ierr.NewErrorf("invoice %s has no running Dunning run", invoiceID).
		WithHint("This invoice has no running Dunning run.").
		Mark(ierr.ErrNotFound)
}
