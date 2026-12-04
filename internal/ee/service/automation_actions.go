package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// AutomationActions validates and executes existing business actions for every trigger.
type AutomationActions interface {
	Validate(string, json.RawMessage) error
	Execute(context.Context, automation.ActionCommand) (*automation.ActionResult, error)
}

type automationActions struct {
	p        ServiceParams
	handlers map[string]func(context.Context, automation.ActionCommand, models.WorkflowActionConfig) (*automation.ActionResult, error)
}

// NewAutomationActions reuses customer, wallet and subscription services without another runner.
func NewAutomationActions(p ServiceParams) AutomationActions {
	s := &automationActions{p: p}
	s.handlers = map[string]func(context.Context, automation.ActionCommand, models.WorkflowActionConfig) (*automation.ActionResult, error){
		"create_customer":     s.customer,
		"create_wallet":       s.wallet,
		"create_subscription": s.subscription,
	}
	return s
}

func actionConfiguration(kind string, raw json.RawMessage) (models.WorkflowActionConfig, error) {
	var config models.WorkflowActionConfig
	switch kind {
	case "create_customer":
		config = &models.CreateCustomerActionConfig{}
	case "create_wallet":
		config = &models.CreateWalletActionConfig{}
	case "create_subscription":
		config = &models.CreateSubscriptionActionConfig{}
	default:
		return nil, automationInvalid("unsupported business action")
	}
	if err := json.Unmarshal(raw, config); err != nil {
		return nil, automationInvalid("invalid business action configuration")
	}
	var discriminator struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(raw, &discriminator); err != nil || (discriminator.Action != "" && discriminator.Action != kind) {
		return nil, automationInvalid("business action discriminator does not match")
	}
	return config, config.Validate()
}

func (s *automationActions) Validate(kind string, raw json.RawMessage) error {
	_, err := actionConfiguration(kind, raw)
	return err
}

func actionDigest(value string) string {
	h := sha256.Sum256([]byte(value))
	return hex.EncodeToString(h[:16])
}

func actionFingerprint(c automation.ActionCommand) string {
	var value any
	_ = json.Unmarshal(c.Config, &value)
	canonical, _ := json.Marshal(value)
	var event string
	if c.EventTimestamp != nil {
		event = c.EventTimestamp.UTC().String()
	}
	return actionDigest(c.Type + ":" + c.CustomerID + ":" + event + ":" + string(canonical))
}

func actionResult(id, kind string, payload any) (*automation.ActionResult, error) {
	data, err := json.Marshal(payload)
	return &automation.ActionResult{ResourceID: id, ResourceType: kind, Payload: data}, err
}

func (s *automationActions) Execute(ctx context.Context, command automation.ActionCommand) (*automation.ActionResult, error) {
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" || command.Key == "" {
		return nil, automationInvalid("business action requires tenant, environment and a stable key")
	}
	config, err := actionConfiguration(command.Type, command.Config)
	if err != nil {
		return nil, err
	}
	ctx = types.WithForceWriter(ctx)
	var result *automation.ActionResult
	err = s.p.DB.WithTx(ctx, func(tx context.Context) error {
		key := types.GetTenantID(tx) + ":" + types.GetEnvironmentID(tx) + ":" + command.Key
		if err := s.p.DB.LockWithWait(tx, postgres.LockRequest{Key: "automation-action:" + key}); err != nil {
			return err
		}
		var err error
		result, err = s.handlers[command.Type](tx, command, config)
		return err
	})
	return result, err
}

func (s *automationActions) customer(ctx context.Context, c automation.ActionCommand, _ models.WorkflowActionConfig) (*automation.ActionResult, error) {
	svc := NewCustomerService(s.p)
	if c.CustomerID != "" {
		existing, err := svc.GetCustomer(ctx, c.CustomerID)
		if err != nil {
			return nil, err
		}
		return actionResult(existing.ID, "customer", models.CreateCustomerActivityResult{CustomerID: existing.ID, ExternalID: existing.ExternalID, Name: existing.Name, Email: existing.Email})
	}
	if c.ExternalCustomerID == "" {
		return nil, automationInvalid("external customer identity is required")
	}
	existing, err := svc.GetCustomerByLookupKey(ctx, c.ExternalCustomerID)
	if err == nil {
		return actionResult(existing.ID, "customer", models.CreateCustomerActivityResult{CustomerID: existing.ID, ExternalID: existing.ExternalID, Name: existing.Name, Email: existing.Email})
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}
	name := c.Name
	if name == "" {
		name = c.ExternalCustomerID
	}
	created, err := svc.CreateCustomer(ctx, dto.CreateCustomerRequest{ExternalID: c.ExternalCustomerID, Name: name, Email: c.Email, Metadata: types.Metadata{"created_by_workflow": "true"}, SkipOnboardingWorkflow: true})
	if err != nil {
		return nil, err
	}
	return actionResult(created.ID, "customer", models.CreateCustomerActivityResult{CustomerID: created.ID, ExternalID: created.ExternalID, Name: created.Name, Email: created.Email})
}

const actionKeyMetadata = "automation_action_key"
const actionConfigMetadata = "automation_action_config"

func (s *automationActions) wallet(ctx context.Context, c automation.ActionCommand, config models.WorkflowActionConfig) (*automation.ActionResult, error) {
	if c.CustomerID == "" {
		return nil, automationInvalid("wallet action requires a customer")
	}
	if _, err := s.p.CustomerRepo.Get(ctx, c.CustomerID); err != nil {
		return nil, err
	}
	wallets, err := s.p.WalletRepo.GetWalletsByCustomerID(ctx, c.CustomerID)
	if err != nil {
		return nil, err
	}
	for _, w := range wallets {
		if w.Metadata[actionKeyMetadata] != c.Key {
			continue
		}
		if w.Metadata[actionConfigMetadata] != actionFingerprint(c) {
			return nil, automationInvalid("action identity was reused with different configuration")
		}
		return actionResult(w.ID, "wallet", models.CreateWalletActivityResult{WalletID: w.ID, CustomerID: w.CustomerID, Currency: w.Currency, ConversionRate: w.ConversionRate.String(), WalletType: w.WalletType, Status: w.WalletStatus})
	}
	cfg := config.(*models.CreateWalletActionConfig)
	converted, err := cfg.ToDTO(&models.WorkflowActionParams{CustomerID: c.CustomerID, Currency: cfg.Currency})
	if err != nil {
		return nil, err
	}
	req := converted.(*dto.CreateWalletRequest)
	req.Metadata = types.Metadata{actionKeyMetadata: c.Key, actionConfigMetadata: actionFingerprint(c)}
	w, err := NewWalletService(s.p).CreateWallet(ctx, req)
	if err != nil {
		return nil, err
	}
	return actionResult(w.ID, "wallet", models.CreateWalletActivityResult{WalletID: w.ID, CustomerID: c.CustomerID, Currency: w.Currency, ConversionRate: w.ConversionRate.String(), WalletType: w.WalletType, Status: w.WalletStatus})
}

func (s *automationActions) subscription(ctx context.Context, c automation.ActionCommand, config models.WorkflowActionConfig) (*automation.ActionResult, error) {
	if c.CustomerID == "" {
		return nil, automationInvalid("subscription action requires a customer")
	}
	id := "sub_" + actionDigest(types.GetTenantID(ctx)+":"+types.GetEnvironmentID(ctx)+":"+c.Key)
	existing, err := s.p.SubRepo.Get(ctx, id)
	if err == nil {
		if existing.CustomerID != c.CustomerID || existing.Metadata[actionConfigMetadata] != actionFingerprint(c) {
			return nil, automationInvalid("action identity was reused with different configuration")
		}
		return actionResult(existing.ID, "subscription", models.CreateSubscriptionActivityResult{SubscriptionID: existing.ID, CustomerID: existing.CustomerID, PlanID: existing.PlanID, Currency: existing.Currency, Status: existing.SubscriptionStatus, BillingCycle: existing.BillingCycle, StartDate: &existing.StartDate})
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}
	cfg := config.(*models.CreateSubscriptionActionConfig)
	prices, err := NewPriceService(s.p).GetPricesByPlanID(ctx, dto.GetPricesByPlanRequest{PlanID: cfg.PlanID})
	if err != nil {
		return nil, err
	}
	currency := "USD"
	if len(prices.Items) > 0 && prices.Items[0].Currency != "" {
		currency = prices.Items[0].Currency
	}
	converted, err := cfg.ToDTO(&models.WorkflowActionParams{CustomerID: c.CustomerID, Currency: currency, EventTimestamp: c.EventTimestamp})
	if err != nil {
		return nil, err
	}
	req := converted.(*dto.CreateSubscriptionRequest)
	req.ID = id
	req.Metadata = types.Metadata{actionKeyMetadata: c.Key, actionConfigMetadata: actionFingerprint(c)}
	sub, err := NewSubscriptionService(s.p).CreateSubscription(ctx, *req)
	if err != nil {
		return nil, err
	}
	return actionResult(sub.ID, "subscription", models.CreateSubscriptionActivityResult{SubscriptionID: sub.ID, CustomerID: c.CustomerID, PlanID: sub.PlanID, Currency: sub.Currency, Status: sub.SubscriptionStatus, BillingCycle: sub.BillingCycle, StartDate: &sub.StartDate})
}
