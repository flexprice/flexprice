package events

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/refund"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	temporalmodels "github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

func testLogger() *logger.Logger {
	return &logger.Logger{SugaredLogger: zap.NewNop().Sugar()}
}

func TestProcessMessage_IgnoresUnknownEvent(t *testing.T) {
	h := &handler{
		deps: Deps{
			Logger: testLogger(),
			Config: &config.Configuration{},
		},
		processors: map[types.WebhookEventName]eventProcessor{},
	}

	ev := types.WebhookEvent{
		EventName: "unknown.event",
		TenantID:  "ten_1",
		Payload:   json.RawMessage(`{"x":"y"}`),
	}
	b, _ := json.Marshal(ev)
	msg := message.NewMessage("msg-1", b)

	if err := h.processMessage(context.Background(), msg); err != nil {
		t.Fatalf("expected nil error for unknown event, got %v", err)
	}
}

func TestProcessMessage_CustomerCreatedDispatchError(t *testing.T) {
	h, ok := NewHandler(Deps{
		Logger: testLogger(),
		Config: &config.Configuration{
			IntegrationEvents: config.IntegrationEventsConfig{Enabled: true},
		},
	}).(*handler)
	if !ok {
		t.Fatalf("expected concrete *handler")
	}

	ev := types.WebhookEvent{
		EventName:     types.WebhookEventCustomerCreated,
		TenantID:      "ten_1",
		EnvironmentID: "env_1",
		UserID:        "usr_1",
		Payload:       json.RawMessage(`{"customer_id":"cus_1"}`),
	}
	b, _ := json.Marshal(ev)
	msg := message.NewMessage("msg-2", b)

	if err := h.processMessage(context.Background(), msg); err == nil {
		t.Fatalf("expected error when temporal service is unavailable")
	}
}

type fakeConnectionRepo struct {
	connection.Repository
	options *types.OutboundOptions
}

func (r fakeConnectionRepo) GetByProvider(_ context.Context, _ types.SecretProvider) (*connection.Connection, error) {
	return &connection.Connection{SyncConfig: &types.SyncConfig{Invoice: &types.EntitySyncConfig{Outbound: true, OutboundOptions: r.options}}}, nil
}

type fakeMappedEIMRepo struct {
	entityintegrationmapping.Repository
	unmapped bool
}

func (r fakeMappedEIMRepo) Count(_ context.Context, _ *types.EntityIntegrationMappingFilter) (int, error) {
	if r.unmapped {
		return 0, nil
	}
	return 1, nil
}

type fakeWorkflowRun struct {
	temporalmodels.WorkflowRun
}

func (fakeWorkflowRun) GetID() string    { return "wf_1" }
func (fakeWorkflowRun) GetRunID() string { return "run_1" }

type fakeTemporalService struct {
	temporalservice.TemporalService
	inputs []interface{}
	err    error
}

func (f *fakeTemporalService) ExecuteWorkflow(_ context.Context, _ types.TemporalWorkflowType, params interface{}) (temporalmodels.WorkflowRun, error) {
	f.inputs = append(f.inputs, params)
	if f.err != nil {
		return nil, f.err
	}
	return fakeWorkflowRun{}, nil
}

func TestRunTriggers_WorkflowStartErrors(t *testing.T) {
	alreadyRunning := ierr.NewError("already started").Mark(ierr.ErrAlreadyExists)
	tests := []struct {
		name     string
		startErr error
		opts     []DispatchOption
		wantErrs int
	}{
		{name: "started"},
		{name: "already running is skipped automatically", startErr: alreadyRunning},
		{name: "already running is reported to a manual sync", startErr: alreadyRunning, opts: []DispatchOption{Manual()}, wantErrs: 1},
		{name: "other failure is retried", startErr: ierr.NewError("temporal down").Mark(ierr.ErrInternal), wantErrs: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			temporalSvc := &fakeTemporalService{err: tc.startErr}
			trigger := providerTrigger{types.SecretProviderRazorpay, func() error {
				return executeWorkflow(context.Background(), temporalSvc, testLogger(), types.TemporalRazorpayInvoiceSyncWorkflow, nil, types.SecretProviderRazorpay, "inv_1")
			}}
			if errs := runTriggers([]providerTrigger{trigger}, resolveDispatchOptions(tc.opts)); len(errs) != tc.wantErrs {
				t.Fatalf("want %d errors, got %v", tc.wantErrs, errs)
			}
		})
	}
}

func TestTriggerZohoBooksIfEnabled_MappedInvoice(t *testing.T) {
	tests := []struct {
		name         string
		resync       bool
		unmapped     bool
		options      *types.OutboundOptions
		opts         []DispatchOption
		wantWorkflow bool
	}{
		{name: "automatic sync skips a mapped invoice"},
		{name: "resync starts the workflow", resync: true, wantWorkflow: true},
		{name: "automatic sync starts the workflow for an unmapped invoice", unmapped: true, wantWorkflow: true},
		{name: "sync automatically on starts the workflow", unmapped: true, options: &types.OutboundOptions{SyncAutomatically: lo.ToPtr(true)}, wantWorkflow: true},
		{name: "sync automatically unset starts the workflow", unmapped: true, options: &types.OutboundOptions{}, wantWorkflow: true},
		{name: "sync automatically off skips an automatic sync", unmapped: true, options: &types.OutboundOptions{SyncAutomatically: lo.ToPtr(false)}},
		{name: "sync automatically off runs a manual push", unmapped: true, options: &types.OutboundOptions{SyncAutomatically: lo.ToPtr(false)}, opts: []DispatchOption{Manual()}, wantWorkflow: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			temporalSvc := &fakeTemporalService{}
			in := invoiceVendorSyncInput{
				TenantID:      "ten_1",
				EnvironmentID: "env_1",
				InvoiceID:     "inv_1",
				Resync:        tc.resync,
				Manual:        resolveDispatchOptions(tc.opts).manual,
			}
			connRepo := fakeConnectionRepo{options: tc.options}
			eimRepo := fakeMappedEIMRepo{unmapped: tc.unmapped}

			err := triggerZohoBooksIfEnabled(context.Background(), connRepo, eimRepo, temporalSvc, testLogger(), in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !tc.wantWorkflow {
				if len(temporalSvc.inputs) != 0 {
					t.Fatalf("expected no workflow, got %d", len(temporalSvc.inputs))
				}
				return
			}
			if len(temporalSvc.inputs) != 1 {
				t.Fatalf("expected one workflow, got %d", len(temporalSvc.inputs))
			}
			input, ok := temporalSvc.inputs[0].(*temporalmodels.ZohoBooksInvoiceSyncWorkflowInput)
			if !ok || input.InvoiceID != "inv_1" || input.Resync != tc.resync {
				t.Fatalf("expected Zoho input for inv_1 with Resync %v, got %#v", tc.resync, temporalSvc.inputs[0])
			}
		})
	}
}

func TestProcessMessage_RoutesCreditNoteEventsToZohoBooksSync(t *testing.T) {
	refundCreditNote := &creditnote.CreditNote{ID: "cn_1", InvoiceID: "inv_1", CreditNoteType: types.CreditNoteTypeRefund, CreditNoteStatus: types.CreditNoteStatusFinalized}
	adjustmentCreditNote := &creditnote.CreditNote{ID: "cn_1", InvoiceID: "inv_1", CreditNoteType: types.CreditNoteTypeAdjustment, CreditNoteStatus: types.CreditNoteStatusFinalized}
	tests := []struct {
		name      string
		eventName types.WebhookEventName
		payload   string
		cn        *creditnote.CreditNote
	}{
		{"credit_note.updated", types.WebhookEventCreditNoteUpdated, `{"credit_note_id":"cn_1"}`, adjustmentCreditNote},
		{"refund.succeeded", types.WebhookEventRefundSucceeded, `{"refund_id":"ref_1"}`, refundCreditNote},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, ok := NewHandler(Deps{
				Logger:         testLogger(),
				Config:         &config.Configuration{IntegrationEvents: config.IntegrationEventsConfig{Enabled: true}},
				ConnectionRepo: &cnDispatchConnectionRepo{conn: zohoConnection(true, true)},
				EIMRepo:        &cnPushMappingRepo{},
				CreditNoteRepo: &cnDispatchCreditNoteRepo{cn: tt.cn},
				RefundRepo: &cnDispatchRefundRepo{refunds: []*refund.Refund{
					{ID: "ref_1", InvoiceID: "inv_1", CreditNoteID: lo.ToPtr("cn_1"), RefundStatus: types.RefundStatusSucceeded},
				}},
				EntityScope: &cnDispatchEntityScope{},
			}).(*handler)
			if !ok {
				t.Fatalf("expected concrete *handler")
			}

			ev := types.WebhookEvent{EventName: tt.eventName, TenantID: "ten_1", EnvironmentID: "env_1", Payload: json.RawMessage(tt.payload)}
			b, _ := json.Marshal(ev)

			// Reaching the workflow start without a Temporal service shows the event was routed
			// all the way to the Zoho Books credit note sync.
			if err := h.processMessage(context.Background(), message.NewMessage("msg-cn", b)); !errors.Is(err, errTemporalUnavailable) {
				t.Fatalf("expected the workflow start to fail without a temporal service, got %v", err)
			}
		})
	}
}
