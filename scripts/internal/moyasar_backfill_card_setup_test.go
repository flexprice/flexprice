package internal

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	moyasarwebhook "github.com/flexprice/flexprice/internal/integration/moyasar/webhook"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type backfillMoyasarClient struct {
	moyasar.MoyasarClient
	charges []*moyasar.MoyasarPayment
	voided  []string
}

func (c *backfillMoyasarClient) ListPaymentsByMetadata(_ context.Context, key, value string) ([]moyasar.MoyasarPayment, error) {
	var out []moyasar.MoyasarPayment
	for _, charge := range c.charges {
		if charge.Metadata[key] == value {
			out = append(out, *charge)
		}
	}
	return out, nil
}

func (c *backfillMoyasarClient) VoidPayment(_ context.Context, id string) (*moyasar.MoyasarPayment, error) {
	c.voided = append(c.voided, id)
	charge, _ := lo.Find(c.charges, func(ch *moyasar.MoyasarPayment) bool { return ch.ID == id })
	charge.Status = string(moyasar.MoyasarPaymentStatusVoided)
	return charge, nil
}

type recordingScope struct {
	interfaces.BillingEntityScope
	scoped []string
	err    error
}

func (s *recordingScope) ScopeToPayment(ctx context.Context, p *payment.Payment) (context.Context, error) {
	s.scoped = append(s.scoped, p.ID)
	return ctx, s.err
}

type MoyasarBackfillCardSetupSuite struct {
	testutil.BaseServiceTestSuite
	backfill  *moyasarCardSetupBackfill
	lifecycle *payments.PaymentLifecycle
	client    *backfillMoyasarClient
	scope     *recordingScope
	customer  *customer.Customer
}

func TestMoyasarBackfillCardSetup(t *testing.T) {
	suite.Run(t, new(MoyasarBackfillCardSetupSuite))
}

func (s *MoyasarBackfillCardSetupSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()

	stores := s.GetStores()
	params := service.ServiceParams{
		Logger:           s.GetLogger(),
		Config:           s.GetConfig(),
		DB:               s.GetDB(),
		CustomerRepo:     stores.CustomerRepo,
		InvoiceRepo:      stores.InvoiceRepo,
		PaymentRepo:      stores.PaymentRepo,
		SettingsRepo:     stores.SettingsRepo,
		ConnectionRepo:   stores.ConnectionRepo,
		EventPublisher:   s.GetPublisher(),
		WebhookPublisher: s.GetWebhookPublisher(),
	}
	s.lifecycle = payments.NewPaymentLifecycle(service.NewPaymentService(params), service.NewInvoiceService(params), s.GetLogger())

	s.client = &backfillMoyasarClient{}
	s.scope = &recordingScope{}
	moyasarIntegration := &integration.MoyasarIntegration{
		Client:         s.client,
		WebhookHandler: moyasarwebhook.NewHandler(s.client, nil, nil, nil, s.lifecycle, s.GetLogger()),
	}
	s.backfill = &moyasarCardSetupBackfill{
		connectionRepo: stores.ConnectionRepo,
		paymentRepo:    stores.PaymentRepo,
		scope:          s.scope,
		moyasar: func(context.Context) (*integration.MoyasarIntegration, error) {
			return moyasarIntegration, nil
		},
	}
	s.Require().NoError(stores.ConnectionRepo.Create(s.GetContext(), &connection.Connection{
		ID:            "conn_moyasar_backfill",
		Name:          "Moyasar",
		ProviderType:  types.SecretProviderMoyasar,
		EnvironmentID: types.GetEnvironmentID(s.GetContext()),
		BaseModel:     types.GetDefaultBaseModel(s.GetContext()),
	}))

	s.customer = &customer.Customer{
		ID:         "cust_moyasar_backfill",
		ExternalID: "ext_cust_moyasar_backfill",
		Name:       "Moyasar Backfill Customer",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.Require().NoError(stores.CustomerRepo.Create(s.GetContext(), s.customer))
}

// failedSetupPayment is a card-setup payment a decline marked FAILED before this fix, storing the
// declined charge's ID.
func (s *MoyasarBackfillCardSetupSuite) failedSetupPayment(declinedChargeID string) string {
	id, err := s.lifecycle.InitiatePayment(s.GetContext(), payments.InitiatePaymentParams{
		DestinationType:   types.PaymentDestinationTypeCustomer,
		DestinationID:     s.customer.ID,
		PaymentMethodType: types.PaymentMethodTypeCard,
		Gateway:           string(types.PaymentGatewayTypeMoyasar),
		Amount:            decimal.NewFromInt(1),
		Currency:          moyasar.DefaultCurrency,
	})
	s.Require().NoError(err)
	s.Require().NoError(s.lifecycle.RecordPaymentFailure(s.GetContext(), payments.RecordPaymentFailureParams{
		FlexpricePaymentID: id,
		GatewayPaymentID:   declinedChargeID,
		ErrorMessage:       "card declined",
	}))
	return id
}

// charge is a Moyasar charge the checkout form created for a Flexprice payment.
func (s *MoyasarBackfillCardSetupSuite) charge(flexpricePaymentID, chargeID string, status moyasar.MoyasarPaymentStatus) {
	s.client.charges = append(s.client.charges, &moyasar.MoyasarPayment{
		ID:       chargeID,
		Status:   string(status),
		Amount:   100,
		Currency: "SAR",
		Metadata: map[string]string{"flexprice_payment_id": flexpricePaymentID},
	})
}

func (s *MoyasarBackfillCardSetupSuite) run() moyasarCardSetupBackfillSummary {
	summary, err := s.backfill.run(s.GetContext())
	s.Require().NoError(err)
	return summary
}

func (s *MoyasarBackfillCardSetupSuite) customerPaymentCount() int {
	filter := types.NewNoLimitPaymentFilter()
	filter.DestinationID = lo.ToPtr(s.customer.ID)
	list, err := s.GetStores().PaymentRepo.List(s.GetContext(), filter)
	s.Require().NoError(err)
	return len(list)
}

func (s *MoyasarBackfillCardSetupSuite) paymentStatus(id string) types.PaymentStatus {
	p, err := s.GetStores().PaymentRepo.Get(s.GetContext(), id)
	s.Require().NoError(err)
	return p.PaymentStatus
}

func (s *MoyasarBackfillCardSetupSuite) TestPaidRetryAfterDecline_ReturnsPaidCharge() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_declined", moyasar.MoyasarPaymentStatusFailed)
	s.charge(failedID, "mp_paid", moyasar.MoyasarPaymentStatusPaid)

	summary := s.run()

	s.Equal(1, summary.scanned)
	s.Equal(1, summary.returned)
	s.Equal(map[string]int{"failed": 1}, summary.skippedByStatus)
	s.Zero(summary.errors)
	s.Equal([]string{failedID}, s.scope.scoped)
	s.Equal([]string{"mp_paid"}, s.client.voided)
	s.Equal(types.PaymentStatusFailed, s.paymentStatus(failedID))
	s.Equal(1, s.customerPaymentCount())
}

func (s *MoyasarBackfillCardSetupSuite) TestCapturedCharge_Returned() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_captured", moyasar.MoyasarPaymentStatusCaptured)

	summary := s.run()

	s.Equal(1, summary.returned)
	s.Equal([]string{"mp_captured"}, s.client.voided)
}

func (s *MoyasarBackfillCardSetupSuite) TestOnlyDeclinedCharges_Skipped() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_declined", moyasar.MoyasarPaymentStatusFailed)

	summary := s.run()

	s.Equal(1, summary.scanned)
	s.Zero(summary.returned)
	s.Equal(map[string]int{"failed": 1}, summary.skippedByStatus)
	s.Empty(s.client.voided)
}

func (s *MoyasarBackfillCardSetupSuite) TestAlreadyVoidedCharge_Skipped() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_voided", moyasar.MoyasarPaymentStatusVoided)

	summary := s.run()

	s.Equal(map[string]int{"voided": 1}, summary.skippedByStatus)
	s.Empty(s.client.voided)
}

func (s *MoyasarBackfillCardSetupSuite) TestRerun_ReturnsNothingAgain() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_paid", moyasar.MoyasarPaymentStatusPaid)
	s.Equal(1, s.run().returned)

	summary := s.run()

	s.Zero(summary.returned)
	s.Zero(summary.errors)
	s.Equal(map[string]int{"voided": 1}, summary.skippedByStatus)
	s.Equal([]string{"mp_paid"}, s.client.voided)
}

func (s *MoyasarBackfillCardSetupSuite) TestDryRun_ChangesNothing() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_paid", moyasar.MoyasarPaymentStatusPaid)
	s.backfill.dryRun = true

	summary := s.run()

	s.Equal(1, summary.wouldReturn)
	s.Zero(summary.returned)
	s.Empty(s.client.voided)
}

func (s *MoyasarBackfillCardSetupSuite) TestScopeError_CountedAndSkipped() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_paid", moyasar.MoyasarPaymentStatusPaid)
	s.scope.err = errors.New("payment connection was removed")

	summary := s.run()

	s.Equal(1, summary.errors)
	s.Zero(summary.returned)
	s.Empty(s.client.voided)
}

func (s *MoyasarBackfillCardSetupSuite) TestNoMoyasarConnection_NothingScanned() {
	failedID := s.failedSetupPayment("mp_declined")
	s.charge(failedID, "mp_paid", moyasar.MoyasarPaymentStatusPaid)
	s.GetStores().ConnectionRepo.(*testutil.InMemoryConnectionStore).Clear()

	summary := s.run()

	s.Zero(summary.scanned)
	s.Zero(summary.returned)
	s.Empty(s.client.voided)
	s.Empty(s.scope.scoped)
}
