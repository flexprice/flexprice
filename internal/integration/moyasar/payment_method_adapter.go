package moyasar

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/paymentmethod"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
)

// PaymentMethodAdapter reads the cards the card-setup webhook saved to payment_methods.
// Moyasar has no customer vault to query, so the table is the only record of a card.
type PaymentMethodAdapter struct {
	paymentMethodRepo paymentmethod.Repository
}

func NewPaymentMethodAdapter(paymentMethodRepo paymentmethod.Repository) *PaymentMethodAdapter {
	return &PaymentMethodAdapter{paymentMethodRepo: paymentMethodRepo}
}

func (a *PaymentMethodAdapter) ListSavedMethods(ctx context.Context, customerID string) ([]interfaces.ProviderPaymentMethod, error) {
	gateway := string(types.PaymentGatewayTypeMoyasar)
	filter := types.NewNoLimitPaymentMethodFilter()
	filter.CustomerID = &customerID
	filter.Gateway = &gateway

	saved, err := a.paymentMethodRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Autopay charges the card GetDefaultForCustomer returns, so that card is the default.
	chargedMethodID := ""
	charged, err := a.paymentMethodRepo.GetDefaultForCustomer(ctx, customerID, gateway)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, err
	}
	if charged != nil {
		chargedMethodID = charged.ID
	}

	methods := make([]interfaces.ProviderPaymentMethod, 0, len(saved))
	for _, pm := range saved {
		isActive := pm.PaymentMethodStatus == types.PaymentMethodStatusActive
		// The Moyasar token is a charge credential, so callers get the payment method id instead.
		methods = append(methods, interfaces.ProviderPaymentMethod{
			GatewayMethodID:     pm.ID,
			Method:              pm.Type,
			CreatedAt:           pm.CreatedAt,
			Card:                cardDetailsFromMethod(pm),
			InstantlyChargeable: isActive,
			IsDefault:           pm.ID == chargedMethodID,
			Active:              isActive,
		})
	}
	return methods, nil
}

// cardDetailsFromMethod reads the brand and masked number the webhook copied from the Moyasar payment source.
func cardDetailsFromMethod(pm *paymentmethod.PaymentMethod) *types.CardDetails {
	if pm.Type != types.PaymentMethodTypeCard {
		return nil
	}

	card := &types.CardDetails{}
	if brand, ok := pm.MethodDetails["company"].(string); ok {
		card.Brand = brand
	}
	if maskedNumber, ok := pm.MethodDetails["number"].(string); ok && len(maskedNumber) >= 4 {
		card.Last4 = maskedNumber[len(maskedNumber)-4:]
	}
	return card
}

func (a *PaymentMethodAdapter) DeleteSavedMethod(ctx context.Context, customerID, gatewayMethodID string) error {
	return errSavedMethodNotManaged()
}

func (a *PaymentMethodAdapter) SetDefaultSavedMethod(ctx context.Context, customerID, gatewayMethodID string) error {
	return errSavedMethodNotManaged()
}

// CreateSetupLink is not offered here because Moyasar cards are added through the setup intent checkout page.
func (a *PaymentMethodAdapter) CreateSetupLink(ctx context.Context, req interfaces.SetupLinkRequest) (*interfaces.SetupLinkResponse, error) {
	return nil, errSavedMethodNotManaged()
}

func (a *PaymentMethodAdapter) GetAttemptDetails(ctx context.Context, gatewayPaymentID string) (*types.PaymentAttemptDetails, error) {
	return nil, ierr.NewError("moyasar attempt details are not supported").
		WithHint("Moyasar does not report attempt details").
		Mark(ierr.ErrNotImplemented)
}

func errSavedMethodNotManaged() error {
	return ierr.NewError("moyasar saved payment methods can only be listed").
		WithHint("Add a Moyasar card through the setup intent checkout page").
		Mark(ierr.ErrNotImplemented)
}
