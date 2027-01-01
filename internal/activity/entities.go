package activity

import (
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/alias"
	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/billingterm"
	"github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/paymentmethod"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/planversion"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/types"
)

// Registrations returns the v1 registrations.
func Registrations() *Registry {
	reg, err := NewRegistry(
		Registration{
			EntityType: types.SystemEntityTypeCustomer, EntName: "Customer",
			Snapshot: snapshotOf(customer.FromEnt),
			Label:    []string{"external_id"},
			Actions:  []Action{CustomerArchived, CustomerBillingEntityChanged},
		},
		Registration{
			EntityType: types.SystemEntityTypeSubscription, EntName: "Subscription",
			Snapshot: snapshotOf(subscription.GetSubscriptionFromEnt),
			Actions:  []Action{SubscriptionArchived, SubscriptionCancelled, SubscriptionPlanChanged, SubscriptionActivated, SubscriptionPaused, SubscriptionResumed},
		},
		Registration{
			EntityType: types.SystemEntityTypeInvoice, EntName: "Invoice",
			Snapshot: snapshotOf(invoice.FromEnt),
			Label:    []string{"invoice_number"},
			Actions:  []Action{InvoiceDeleted, InvoiceVoided, InvoiceFinalized, InvoiceRefunded, InvoicePaid},
		},
		Registration{
			EntityType: types.SystemEntityTypeCreditNote, EntName: "CreditNote",
			Snapshot: snapshotOf(creditnote.FromEnt),
			Label:    []string{"credit_note_number"},
			Actions:  []Action{CreditNoteVoided, CreditNoteFinalized},
		},
		Registration{
			EntityType: types.SystemEntityTypeWallet, EntName: "Wallet",
			Snapshot: snapshotOf(wallet.FromEnt),
			Label:    []string{"name"},
			Actions:  []Action{WalletTerminated, WalletToppedUp},
		},
		Registration{
			EntityType: types.SystemEntityTypePayment, EntName: "Payment",
			Snapshot: snapshotOf(payment.FromEnt),
			Actions:  []Action{PaymentArchived, PaymentVoided, PaymentRefunded, PaymentFailed, PaymentSucceeded},
		},
		Registration{
			EntityType: types.SystemEntityTypePaymentMethod, EntName: "PaymentMethod",
			Snapshot: snapshotOf(paymentmethod.FromEnt),
		},
		Registration{
			EntityType: types.SystemEntityTypeRefund, EntName: "Refund",
			Snapshot: snapshotOf(refund.FromEnt),
			Actions:  []Action{RefundFailed, RefundSucceeded},
		},
		Registration{
			EntityType: types.SystemEntityTypeBankTransaction, EntName: "BankTransaction",
			Snapshot: snapshotOf(banktransaction.FromEnt),
			Label:    []string{"file_name", "id"},
			Actions:  []Action{BankTransactionConfirmed, BankTransactionIgnored, BankTransactionReopened},
		},
		Registration{
			EntityType: types.SystemEntityTypeAlias, EntName: "Alias",
			Snapshot: snapshotOf(alias.FromEnt),
			Label:    []string{"entity_type"},
		},
		Registration{
			EntityType: types.SystemEntityTypeCheckoutSession, EntName: "CheckoutSession",
			Snapshot: snapshotOf(checkout.FromEnt),
			Actions:  []Action{CheckoutSessionArchived, CheckoutSessionCompleted, CheckoutSessionFailed, CheckoutSessionExpired},
		},
		Registration{
			EntityType: types.SystemEntityTypePlan, EntName: "Plan",
			Snapshot: snapshotOf(plan.FromEnt),
			Label:    []string{"name"},
			Actions:  []Action{PlanArchived},
		},
		Registration{
			EntityType: types.SystemEntityTypePlanVersion, EntName: "PlanVersion",
			Snapshot: snapshotOf(planversion.FromEnt),
			Actions:  []Action{PlanVersionPublished},
		},
		Registration{
			EntityType: types.SystemEntityTypePrice, EntName: "Price",
			Snapshot: snapshotOf(price.FromEnt),
			Label:    []string{"display_name", "lookup_key"},
			Actions:  []Action{PriceTerminated, PriceProductChanged},
		},
		Registration{
			EntityType: types.SystemEntityTypeFeature, EntName: "Feature",
			Snapshot: snapshotOf(feature.FromEnt),
			Label:    []string{"name"},
			Actions:  []Action{FeatureArchived, FeatureProductChanged},
		},
		// The domain product has no exported fields, so the stored row is the snapshot.
		Registration{
			EntityType: types.SystemEntityTypeProduct, EntName: "Product",
			Snapshot: snapshotOf(func(e *ent.Product) *ent.Product { return e }),
			Label:    []string{"name"},
			Actions:  []Action{ProductArchived},
		},
		Registration{
			EntityType: types.SystemEntityTypeBillingTerm, EntName: "BillingTerm",
			Snapshot: snapshotOf(billingterm.TermFromEnt),
			Label:    []string{"invoice_label", "kind"},
		},
		Registration{
			EntityType: types.SystemEntityTypeBillingInstalment, EntName: "BillingInstalment",
			Snapshot: snapshotOf(billingterm.InstalmentFromEnt),
			Label:    []string{"invoice_label"},
		},
		Registration{
			EntityType: types.SystemEntityTypeContract, EntName: "Contract",
			Snapshot:   snapshotOf(contractSnapshotFromEnt),
			Actions:    []Action{ContractArchived, ContractCancelled, ContractEnded, ContractActivated, ContractDrafted},
			SkipUpdate: isDraftContract,
		},
	)
	if err != nil {
		panic(err)
	}
	return reg
}
