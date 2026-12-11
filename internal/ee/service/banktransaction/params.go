package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/user"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// Params is what the bank-transaction services run on: the package's own repositories, the repositories it reads,
// the invoice, wallet and customer services it writes through, and the settings and journal hooks it calls.
type Params struct {
	Logger *logger.Logger
	DB     postgres.IClient

	BankTransactionRepo banktransaction.Repository
	CustomerAliasRepo   paymentmatching.CustomerAliasRepository
	TransactionRepo     paymentmatching.TransactionRepository

	// PaymentRepo writes the payments a confirmation makes; the others are read only.
	PaymentRepo                  payment.Repository
	InvoiceRepo                  invoice.Repository
	CustomerRepo                 customer.Repository
	RefundRepo                   refund.Repository
	WalletRepo                   wallet.Repository
	EntityIntegrationMappingRepo entityintegrationmapping.Repository
	// UserRepo names the people who confirmed or ignored a line.
	UserRepo user.Repository

	Invoices  service.InvoiceService
	Wallets   service.WalletService
	Customers service.CustomerService

	PaymentReclassifier *PaymentReclassifier
	PaymentPayerMatcher *PaymentPayerMatcher
	// XLSReader reads legacy .xls statements; nil where no statement is imported.
	XLSReader *LegacyXLSReader

	hooks serviceHooks
}

// NewParams takes from the service params only what the bank-transaction services use.
func NewParams(params service.ServiceParams, reclassifier *PaymentReclassifier, matcher *PaymentPayerMatcher, xlsReader *LegacyXLSReader) Params {
	return Params{
		Logger:                       params.Logger,
		DB:                           params.DB,
		BankTransactionRepo:          params.BankTransactionRepo,
		CustomerAliasRepo:            params.CustomerAliasRepo,
		TransactionRepo:              params.TransactionRepo,
		PaymentRepo:                  params.PaymentRepo,
		InvoiceRepo:                  params.InvoiceRepo,
		CustomerRepo:                 params.CustomerRepo,
		RefundRepo:                   params.RefundRepo,
		WalletRepo:                   params.WalletRepo,
		EntityIntegrationMappingRepo: params.EntityIntegrationMappingRepo,
		UserRepo:                     params.UserRepo,
		Invoices:                     service.NewInvoiceService(params),
		Wallets:                      service.NewWalletService(params),
		Customers:                    service.NewCustomerService(params),
		PaymentReclassifier:          reclassifier,
		PaymentPayerMatcher:          matcher,
		XLSReader:                    xlsReader,
		hooks:                        serviceHooks{params: params},
	}
}

// serviceHooks are the service-layer functions that take the whole service params: the settings this package reads
// and writes, the payment journal and the checkout gate. Nothing else in the package reaches the service params.
type serviceHooks struct {
	params service.ServiceParams
}

func (h serviceHooks) autoApplySetting(ctx context.Context) (types.BankTransactionAutoApplyConfig, error) {
	return service.BankTransactionAutoApply(ctx, h.params)
}

func (h serviceHooks) bankStatementAccounts(ctx context.Context) (types.BankStatementAccountsConfig, error) {
	return service.BankStatementAccounts(ctx, h.params)
}

func (h serviceHooks) mergeBankStatementAccounts(ctx context.Context, changes map[string]*types.BankStatementAccount) error {
	return service.MergeBankStatementAccounts(ctx, h.params, changes)
}

func (h serviceHooks) postPaymentJournal(ctx context.Context, paymentID string) {
	service.PostPaymentJournal(ctx, h.params, paymentID)
}

func (h serviceHooks) checkInvoiceCheckoutGate(ctx context.Context, inv *invoice.Invoice, operation string) error {
	return service.CheckInvoiceCheckoutGate(ctx, h.params, inv, operation)
}

// reclassifyListener matches a customer's pending bank lines again when the service layer reports its invoices changed.
type reclassifyListener struct {
	reclassifier *PaymentReclassifier
	matcher      *PaymentPayerMatcher
}

// NewBankTransactionReclassifier is the service layer's hook into the background reclassifier.
func NewBankTransactionReclassifier(reclassifier *PaymentReclassifier, matcher *PaymentPayerMatcher) service.BankTransactionReclassifier {
	return &reclassifyListener{reclassifier: reclassifier, matcher: matcher}
}

func (l *reclassifyListener) Reclassify(ctx context.Context, params service.ServiceParams, customerID string) {
	l.reclassifier.Enqueue(ctx, NewParams(params, l.reclassifier, l.matcher, nil), customerID)
}
