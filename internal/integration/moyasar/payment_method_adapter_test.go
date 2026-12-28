package moyasar

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/paymentmethod"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savedCardRepo returns fixed rows and picks the charged card the way the ent
// repository does: default first, then newest, active only.
type savedCardRepo struct {
	paymentmethod.Repository
	methods []*paymentmethod.PaymentMethod
}

func (r *savedCardRepo) List(_ context.Context, f *types.PaymentMethodFilter) ([]*paymentmethod.PaymentMethod, error) {
	out := []*paymentmethod.PaymentMethod{}
	for _, pm := range r.methods {
		if pm.CustomerID == *f.CustomerID && string(pm.Gateway) == *f.Gateway {
			out = append(out, pm)
		}
	}
	return out, nil
}

func (r *savedCardRepo) GetDefaultForCustomer(_ context.Context, customerID, gateway string) (*paymentmethod.PaymentMethod, error) {
	var charged *paymentmethod.PaymentMethod
	for _, pm := range r.methods {
		if pm.CustomerID != customerID || string(pm.Gateway) != gateway || pm.PaymentMethodStatus != types.PaymentMethodStatusActive {
			continue
		}
		if charged == nil || (pm.IsDefault && !charged.IsDefault) || (pm.IsDefault == charged.IsDefault && pm.CreatedAt.After(charged.CreatedAt)) {
			charged = pm
		}
	}
	if charged == nil {
		return nil, ierr.NewError("no default payment method").Mark(ierr.ErrNotFound)
	}
	return charged, nil
}

func savedCard(id, token string, status types.PaymentMethodStatus, isDefault bool, createdAt time.Time) *paymentmethod.PaymentMethod {
	return &paymentmethod.PaymentMethod{
		ID:                  id,
		CustomerID:          "cust_1",
		Type:                types.PaymentMethodTypeCard,
		Gateway:             types.PaymentGatewayTypeMoyasar,
		GatewayMethodID:     token,
		PaymentMethodStatus: status,
		IsDefault:           isDefault,
		MethodDetails:       map[string]interface{}{"company": "visa", "name": "A Customer", "number": "4111-11XX-XXXX-1111"},
		BaseModel:           types.BaseModel{CreatedAt: createdAt},
	}
}

func TestListSavedMethods(t *testing.T) {
	earlier := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Hour)

	tests := []struct {
		name        string
		methods     []*paymentmethod.PaymentMethod
		wantIDs     []string
		wantDefault string
		wantActive  map[string]bool
	}{
		{
			name:        "card saved by setup with is_default false is listed as the card autopay charges",
			methods:     []*paymentmethod.PaymentMethod{savedCard("pm_1", "token_1", types.PaymentMethodStatusActive, false, earlier)},
			wantIDs:     []string{"pm_1"},
			wantDefault: "pm_1",
			wantActive:  map[string]bool{"pm_1": true},
		},
		{
			name: "newest active card is the default when none is flagged",
			methods: []*paymentmethod.PaymentMethod{
				savedCard("pm_1", "token_old", types.PaymentMethodStatusActive, false, earlier),
				savedCard("pm_2", "token_new", types.PaymentMethodStatusActive, false, later),
			},
			wantIDs:     []string{"pm_1", "pm_2"},
			wantDefault: "pm_2",
			wantActive:  map[string]bool{"pm_1": true, "pm_2": true},
		},
		{
			name: "flagged default wins over a newer card",
			methods: []*paymentmethod.PaymentMethod{
				savedCard("pm_1", "token_flagged", types.PaymentMethodStatusActive, true, earlier),
				savedCard("pm_2", "token_new", types.PaymentMethodStatusActive, false, later),
			},
			wantIDs:     []string{"pm_1", "pm_2"},
			wantDefault: "pm_1",
			wantActive:  map[string]bool{"pm_1": true, "pm_2": true},
		},
		{
			name:        "inactive card is listed but is neither active nor default",
			methods:     []*paymentmethod.PaymentMethod{savedCard("pm_1", "token_dead", types.PaymentMethodStatusInactive, false, earlier)},
			wantIDs:     []string{"pm_1"},
			wantDefault: "",
			wantActive:  map[string]bool{"pm_1": false},
		},
		{
			name:    "customer with no saved card gets an empty list",
			methods: nil,
			wantIDs: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter := NewPaymentMethodAdapter(&savedCardRepo{methods: tt.methods})

			got, err := adapter.ListSavedMethods(context.Background(), "cust_1")
			require.NoError(t, err)

			ids := []string{}
			defaultID := ""
			for _, m := range got {
				assert.NotContains(t, m.GatewayMethodID, "token_", "the Moyasar token must not leave Flexprice")
				ids = append(ids, m.GatewayMethodID)
				if m.IsDefault {
					defaultID = m.GatewayMethodID
				}
				assert.Equal(t, tt.wantActive[m.GatewayMethodID], m.Active, "active for %s", m.GatewayMethodID)
				require.NotNil(t, m.Card)
				assert.Equal(t, "visa", m.Card.Brand)
				assert.Equal(t, "1111", m.Card.Last4)
			}
			assert.ElementsMatch(t, tt.wantIDs, ids)
			assert.Equal(t, tt.wantDefault, defaultID)
		})
	}
}
