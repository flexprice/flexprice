package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/alias"
	"github.com/flexprice/flexprice/internal/ee/agents/providers"
	"github.com/flexprice/flexprice/internal/ee/agents/providers/reducto"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	banktransactionsvc "github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/rbac"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/stretchr/testify/assert"
	"go.temporal.io/api/serviceerror"
	sdkclient "go.temporal.io/sdk/client"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
)

var errEnsureSchedules = errors.New("ensure schedules failed")

type startupRollbackTemporalService struct {
	temporalservice.TemporalService
	stopCalls int
}

func (s *startupRollbackTemporalService) Start(context.Context) error { return nil }

func (s *startupRollbackTemporalService) Stop(context.Context) error {
	s.stopCalls++
	return nil
}

type failingScheduleHandle struct {
	models.ScheduleHandle
}

func (failingScheduleHandle) Describe(context.Context) (*sdkclient.ScheduleDescription, error) {
	return nil, serviceerror.NewNotFound("missing")
}

type failingScheduleTemporalClient struct {
	client.TemporalClient
}

func (failingScheduleTemporalClient) GetScheduleHandle(context.Context, string) models.ScheduleHandle {
	return failingScheduleHandle{}
}

func (failingScheduleTemporalClient) CreateSchedule(context.Context, models.CreateScheduleOptions) (models.ScheduleHandle, error) {
	return nil, errEnsureSchedules
}

func TestStartTemporalWorkerStopsAfterScheduleFailure(t *testing.T) {
	temporalSvc := &startupRollbackTemporalService{}
	temporalClient := failingScheduleTemporalClient{}
	lc := fxtest.NewLifecycle(t)
	startTemporalWorker(lc, logger.NewNoopLogger(), temporalClient, temporalSvc, service.ServiceParams{}, nil, nil, nil, nil, nil)

	err := lc.Start(context.Background())
	if !errors.Is(err, errEnsureSchedules) {
		t.Fatalf("expected original startup error %v, got %v", errEnsureSchedules, err)
	}
	if temporalSvc.stopCalls != 1 {
		t.Fatalf("expected Temporal service Stop once, got %d calls", temporalSvc.stopCalls)
	}
}

func TestProvideAdminHandlersBuildsEveryHandler(t *testing.T) {
	handlers := reflect.ValueOf(provideAdminHandlers(nil, nil, nil, nil, nil, nil, nil))
	for i := range handlers.NumField() {
		if handlers.Field(i).IsNil() {
			t.Errorf("provideAdminHandlers leaves %s nil", handlers.Type().Field(i).Name)
		}
	}
}

// TestServiceParamsProviders boots the providers on the base params alone, as main's graph supplies them.
func TestServiceParamsProviders(t *testing.T) {
	tests := []struct {
		name    string
		billing config.BillingConfig
	}{
		{"billing_not_configured", config.BillingConfig{}},
		{"billing_configured", config.BillingConfig{
			Enabled:       true,
			Region:        "us",
			APIHost:       "https://billing.example.com/v1",
			APIKey:        "sk_test",
			DefaultPlanID: "plan_free",
			PlanIDs:       []string{"plan_free"},
			DashboardURL:  "https://app.example.com",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := service.ServiceParams{
				Config: &config.Configuration{Billing: tt.billing},
				Logger: logger.NewNoopLogger(),
			}

			var params service.ServiceParams
			app := fxtest.New(t,
				fx.Supply(fx.Annotated{Name: "base", Target: base}),
				fx.Supply(&rbac.RBACService{}),
				// Nylas is not configured: the mailbox service takes a nil client.
				fx.Provide(func() (nylas.Client, security.EncryptionService) { return nil, nil }),
				serviceParamsProviders(),
				fx.Populate(&params),
			)
			app.RequireStart().RequireStop()

			assert.NotNil(t, params.RevenueFacts)
			assert.NotNil(t, params.SelfBilling, "self-billing is always wired; it is a no-op unless configured")
			assert.NotNil(t, params.Mailboxes)
			assert.NotNil(t, params.Collections, "billing and the email engine reach dunning collections through it")
		})
	}
}

func TestContractIngestServiceProviders(t *testing.T) {
	var ingest contractsvc.ContractIngestService
	app := fxtest.New(t,
		fx.Supply(&config.Configuration{}, logger.NewNoopLogger()),
		fx.Provide(
			func() contractRepo.Repository { return testutil.NewInMemoryContractStore() },
			func() storage.Resolver { return nil },
			func() interfaces.CustomerService { return nil },
			func() interfaces.ProductService { return nil },
			func() interfaces.PlanService { return nil },
			func() interfaces.SubscriptionService { return nil },
			func() postgres.IClient { return nil },
			func() pobsvc.PerformanceObligationService { return nil },
			func() alias.Repository { return testutil.NewInMemoryAliasStore() },
			contractsvc.NewContractService,
			reducto.NewClient,
			providers.NewClient,
			customersuggestion.NewCustomerSuggestionService,
			provideContractExtractionService,
			contractsvc.NewContractIngestService,
		),
		fx.Populate(&ingest),
	)
	app.RequireStart().RequireStop()

	assert.NotNil(t, ingest)
}

func TestBankTransactionServiceProviders(t *testing.T) {
	var svc banktransactionsvc.BankTransactionService
	app := fxtest.New(t,
		fx.Supply(&config.Configuration{}, logger.NewNoopLogger(), service.ServiceParams{}),
		fx.Provide(
			func() interfaces.CustomerService { return nil },
			func() alias.Repository { return testutil.NewInMemoryAliasStore() },
			providers.NewClient,
			customersuggestion.NewCustomerSuggestionService,
			invoicesuggestion.NewInvoiceSuggestionService,
			banktransactionsvc.NewBankTransactionService,
		),
		fx.Populate(&svc),
	)
	app.RequireStart().RequireStop()

	assert.NotNil(t, svc)
}
