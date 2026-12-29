package dto

import (
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

type ContractResponse struct {
	ID            string `json:"id"`
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	CustomerID    string `json:"customer_id"`
	// Name is the contract's name: the reviewer's, else "Customer · Contract type · Start month".
	Name string `json:"name,omitempty"`
	// DocumentTitle is the title printed on the contract's main document, as read.
	DocumentTitle string           `json:"document_title,omitempty"`
	Currency      string           `json:"currency"`
	TermStart     *time.Time       `json:"term_start,omitempty"`
	TermEnd       *time.Time       `json:"term_end,omitempty"`
	ContractValue *decimal.Decimal `json:"contract_value,omitempty" swaggertype:"string"`
	// ProductValues is how the contract value splits across its products, by product ID. Set only by a search with product_ids.
	ProductValues    map[string]decimal.Decimal     `json:"product_values,omitempty" swaggertype:"object,string"`
	EndedAt          *time.Time                     `json:"ended_at,omitempty"`
	ContractStatus   types.ContractStatus           `json:"contract_status"`
	Status           types.Status                   `json:"status"`
	CreatedAt        time.Time                      `json:"created_at"`
	UpdatedAt        time.Time                      `json:"updated_at"`
	Associations     []*ContractAssociationResponse `json:"associations,omitempty"`
	Document         *types.ContractDocument        `json:"document,omitempty"`
	ExtractionStatus types.ContractExtractionStatus `json:"extraction_status,omitempty"`
	Extraction       json.RawMessage                `json:"extraction,omitempty" swaggertype:"object"`
	ExtractionError  string                         `json:"extraction_error,omitempty"`
}

type ContractAssociationResponse struct {
	ID         string                 `json:"id"`
	EntityType types.RevRecEntityType `json:"entity_type"`
	EntityID   string                 `json:"entity_id"`
	CreatedAt  time.Time              `json:"created_at"`
}

func NewContractResponse(c *contract.Contract) *ContractResponse {
	if c == nil {
		return nil
	}
	return &ContractResponse{
		ID:               c.ID(),
		TenantID:         c.TenantID(),
		EnvironmentID:    c.EnvironmentID(),
		CustomerID:       c.CustomerID(),
		Name:             c.Name(),
		Currency:         c.Currency(),
		TermStart:        c.TermStart(),
		TermEnd:          c.TermEnd(),
		ContractValue:    c.ContractValue(),
		EndedAt:          c.EndedAt(),
		ContractStatus:   c.ContractStatus(),
		Status:           c.Status(),
		CreatedAt:        c.CreatedAt(),
		UpdatedAt:        c.UpdatedAt(),
		Document:         c.Document(),
		ExtractionStatus: c.ExtractionStatus(),
		Extraction:       c.Extraction(),
		ExtractionError:  c.ExtractionError(),
	}
}

// WithAssociations attaches the contract's associations to the response.
func (r *ContractResponse) WithAssociations(associations []*contract.Association) *ContractResponse {
	r.Associations = lo.Map(associations, func(a *contract.Association, _ int) *ContractAssociationResponse {
		return &ContractAssociationResponse{
			ID:         a.ID(),
			EntityType: a.EntityType(),
			EntityID:   a.EntityID(),
			CreatedAt:  a.CreatedAt(),
		}
	})
	return r
}

// WithoutExtraction drops the extraction payload, keeping extraction_status, for list responses.
func (r *ContractResponse) WithoutExtraction() *ContractResponse {
	r.Extraction = nil
	return r
}

// ListContractsResponse represents the response for listing contracts
type ListContractsResponse = types.ListResponse[*ContractResponse] // @name ListContractsResponse

// CompleteDraftRequest completes a draft contract with its subscription and POBs.
type CompleteDraftRequest struct {
	CustomerID string                 `json:"customer_id,omitempty"`
	Customer   *CreateCustomerRequest `json:"customer,omitempty"`
	Currency   string                 `json:"currency" validate:"required,len=3"`
	TermStart  *time.Time             `json:"term_start" validate:"required"`
	TermEnd    time.Time              `json:"term_end" validate:"required"`
	// ContractValue is the agreed total; the performance obligations' allocations must add up to it. Omitted means 0.
	ContractValue decimal.Decimal `json:"contract_value" swaggertype:"string"`
	// Timezone is the IANA timezone the contract, its customer and subscription bill in.
	// Omit to use the customer's timezone, else UTC.
	Timezone string `json:"timezone,omitempty" validate:"omitempty,timezone"`
	// PaymentTermsType sets when the subscription's invoices fall due. Omit to use the tenant's.
	PaymentTermsType *types.PaymentTermsType `json:"payment_terms_type,omitempty"`
	// PaymentTermsDays is the days after the issue date an invoice falls due; only with DAYS.
	PaymentTermsDays *int `json:"payment_terms_days,omitempty" minimum:"1" maximum:"365"`
	// PlanID defaults to a shared plan with no prices.
	PlanID   string                 `json:"plan_id,omitempty"`
	Products []CreateProductRequest `json:"products,omitempty" validate:"omitempty,dive"`
	// Charges set the subscription's frequency: the shortest charge billing period, monthly when there is none.
	Charges                []CreateContractChargeRequest `json:"charges" validate:"required,min=1,dive"`
	PerformanceObligations []CreatePOBRequest            `json:"performance_obligations,omitempty" validate:"omitempty,dive"`
	Activate               bool                          `json:"activate"`
}

// CreateContractChargeRequest creates one price per billing term.
type CreateContractChargeRequest struct {
	ProductID        string          `json:"product_id,omitempty"`
	ProductLookupKey string          `json:"product_lookup_key,omitempty"`
	TotalAmount      decimal.Decimal `json:"total_amount" swaggertype:"string"`
	// BillingPeriod and BillingPeriodCount are how often its recurring terms bill.
	BillingPeriod      types.BillingPeriod `json:"billing_period,omitempty"`
	BillingPeriodCount int                 `json:"billing_period_count,omitempty" validate:"omitempty,min=1"`
	BillingTerms       []BillingTermInput  `json:"billing_terms" validate:"required,min=1,max=100,dive"`
	DisplayName        string              `json:"display_name,omitempty"`
	Description        string              `json:"description,omitempty"`
	Metadata           map[string]string   `json:"metadata,omitempty"`
}

// CreatePOBRequest names its product by product_id, or by product_lookup_key for a product created in the same request.
type CreatePOBRequest struct {
	Name              string                  `json:"name" validate:"required"`
	ProductID         string                  `json:"product_id,omitempty"`
	ProductLookupKey  string                  `json:"product_lookup_key,omitempty"`
	RecognitionMethod types.RecognitionMethod `json:"recognition_method" validate:"required"`
	ServiceStart      time.Time               `json:"service_start" validate:"required"`
	// ServiceEnd is required except for point_in_time, which is delivered on its service_start when omitted.
	ServiceEnd      time.Time       `json:"service_end,omitempty"`
	AllocatedAmount decimal.Decimal `json:"allocated_amount" swaggertype:"string"`
}

func (r *CompleteDraftRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if (r.Customer == nil) == (r.CustomerID == "") {
		return ierr.NewError("set either customer or customer_id").
			WithHint("Name an existing customer or create one, not both").
			Mark(ierr.ErrValidation)
	}
	if !r.TermEnd.After(*r.TermStart) {
		return ierr.NewError("contract term_end must be after term_start").
			WithHint("A contract's term must end after it starts").
			Mark(ierr.ErrValidation)
	}
	if _, err := types.ResolvePaymentTerms(nil, r.PaymentTermsType, r.PaymentTermsDays); err != nil {
		return err
	}
	for _, ch := range r.Charges {
		if err := ch.Validate(); err != nil {
			return err
		}
	}
	if err := maxStoredDecimals(r.ContractValue, "contract_value"); err != nil {
		return err
	}

	allocated := decimal.Zero
	for i := range r.PerformanceObligations {
		p := &r.PerformanceObligations[i]
		if err := p.Validate(); err != nil {
			return err
		}
		allocated = allocated.Add(p.AllocatedAmount)
	}
	if r.ContractValue.IsNegative() || !allocated.Equal(r.ContractValue) {
		return ierr.NewError("performance obligation allocations must add up to the contract value").
			WithHint("Allocate the whole contract value across the performance obligations").
			WithReportableDetails(map[string]any{"contract_value": r.ContractValue, "allocated": allocated}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// maxStoredDecimals rejects an amount finer than the 8 decimal places it is stored with.
func maxStoredDecimals(amount decimal.Decimal, field string) error {
	if amount.Equal(amount.Truncate(8)) {
		return nil
	}
	return ierr.NewErrorf("%s has more than 8 decimal places", field).
		WithHint("Round the amount to at most 8 decimal places").
		Mark(ierr.ErrValidation)
}

// ActivateContractRequest starts a completed draft contract and its subscriptions.
type ActivateContractRequest struct {
	TermStart time.Time `json:"term_start" validate:"required"`
}

func (r *ActivateContractRequest) Validate() error {
	return validator.ValidateRequest(r)
}

func (r *CreateContractChargeRequest) Validate() error {
	if (r.ProductID == "") == (r.ProductLookupKey == "") {
		return ierr.NewError("set either product_id or product_lookup_key").
			WithHint("Name the charge's product once").
			Mark(ierr.ErrValidation)
	}
	if r.BillingPeriod == "" {
		return nil
	}
	if err := r.BillingPeriod.Validate(); err != nil {
		return err
	}
	if r.BillingPeriod == types.BILLING_PERIOD_ONETIME {
		return ierr.NewError("a charge's billing_period cannot be ONETIME").
			WithHint("Use a once billing term for a one-time fee").
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (r *CreatePOBRequest) Validate() error {
	if (r.ProductID == "") == (r.ProductLookupKey == "") {
		return ierr.NewError("set either product_id or product_lookup_key").
			WithHint("Name the performance obligation's product once").
			WithReportableDetails(map[string]any{"name": r.Name}).
			Mark(ierr.ErrValidation)
	}
	if err := r.RecognitionMethod.Validate(); err != nil {
		return err
	}
	if r.AllocatedAmount.IsNegative() {
		return ierr.NewError("allocated_amount must not be negative").
			WithHint("Allocate zero or more to each performance obligation").
			WithReportableDetails(map[string]any{"name": r.Name}).
			Mark(ierr.ErrValidation)
	}
	if err := maxStoredDecimals(r.AllocatedAmount, "allocated_amount"); err != nil {
		return err
	}
	if r.ServiceEnd.IsZero() && r.RecognitionMethod == types.RecognitionMethodPointInTime {
		r.ServiceEnd = r.ServiceStart
	}
	if r.ServiceEnd.IsZero() {
		return ierr.NewError("service_end is required").
			WithHint("Set when the performance obligation's service ends; only point_in_time may omit it").
			WithReportableDetails(map[string]any{"name": r.Name}).
			Mark(ierr.ErrValidation)
	}
	if r.ServiceEnd.Before(r.ServiceStart) {
		return ierr.NewError("service_end is before service_start").
			WithHint("A performance obligation's service must end after it starts").
			WithReportableDetails(map[string]any{"name": r.Name}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SaveContractReviewRequest saves one review step.
type SaveContractReviewRequest struct {
	// Values sets terms of this step by path, e.g. "charges[0].amount": "184000". "" clears a term.
	Values map[string]string `json:"values,omitempty"`
	// Confirmed adds to the confirmed term paths.
	Confirmed []string `json:"confirmed,omitempty"`
	// Customer is the customer decision, saved on the overview step only.
	Customer *ContractReviewCustomer `json:"customer,omitempty"`
	// Products replaces the product decisions by charge path, e.g. "charges[0]"; products step only.
	// Omit it to keep them.
	Products map[string]ContractReviewProduct `json:"products,omitempty" validate:"omitempty,dive"`
	// AddCharges appends a blank charge of each kind after the existing ones; products step only.
	AddCharges []types.ContractChargeKind `json:"add_charges,omitempty" validate:"omitempty,dive,oneof=recurring_fixed one_time"`
	// RemovedCharges replaces the removed charge paths, e.g. "charges[1]"; products step only. Omit it to keep them.
	RemovedCharges []string `json:"removed_charges,omitempty"`
	// Promises are the revenue lines the reviewer changed, each naming its product in source; revenue step only. They
	// replace the earlier changes; omit it to keep them. An amount or timing left out keeps following its product.
	Promises []ContractReviewPromise `json:"promises,omitempty" validate:"omitempty,dive"`
}

// ContractReviewPromise is one performance obligation: the product it is reported against and its value.
type ContractReviewPromise struct {
	// Name is what the promise is called; Ferry AI names it after its product.
	Name string `json:"name,omitempty"`
	// Source is the charge Ferry AI proposed the promise from, e.g. charges[0]; empty for one added by hand.
	Source string `json:"source,omitempty"`
	// ProductID is an existing product; leave it empty for a new product named ProductName.
	ProductID   string `json:"product_id,omitempty"`
	ProductName string `json:"product_name,omitempty"`
	// Value is a plain decimal in the contract's currency; empty when it was cleared.
	Value string `json:"value"`
	// Kind is fixed; only fixed promises count towards the contract value.
	Kind types.ContractPromiseKind `json:"kind" validate:"omitempty,oneof=fixed"`
	// Recognition is straight_line (over ServiceDuration, or from ServiceStart to ServiceEnd), point_in_time
	// (on DeliveryDate) or as_invoiced (each invoice's amount on its date, with no dates of its own).
	Recognition types.RecognitionMethod `json:"recognition" validate:"omitempty,oneof=straight_line point_in_time as_invoiced"`
	// ServiceDuration is a straight_line duration in ServiceDurationUnit (day, month or year), counted from the
	// contract's effective date; set it or the period, never both.
	ServiceDuration     int                               `json:"service_duration,omitempty"`
	ServiceDurationUnit types.ContractServiceDurationUnit `json:"service_duration_unit,omitempty" validate:"omitempty,oneof=day month year"`
	// ServiceStart and ServiceEnd are a straight_line period, YYYY-MM-DD.
	ServiceStart string `json:"service_start,omitempty" format:"date"`
	ServiceEnd   string `json:"service_end,omitempty" format:"date"`
	// DeliveryDate is YYYY-MM-DD, point_in_time only.
	DeliveryDate string `json:"delivery_date,omitempty" format:"date"`
	// FirstDay and LastDay bound the days the revenue is earned; ignored in a request.
	FirstDay string `json:"first_day,omitempty" format:"date" readonly:"true"`
	LastDay  string `json:"last_day,omitempty" format:"date" readonly:"true"`
}

type ContractReviewCustomer struct {
	Choice     types.ContractReviewChoice `json:"choice" validate:"required,oneof=existing new"`
	CustomerID string                     `json:"customer_id,omitempty"`
}

type ContractReviewProduct struct {
	Choice    types.ContractReviewChoice `json:"choice" validate:"required,oneof=existing new"`
	ProductID string                     `json:"product_id,omitempty"`
	// Name is a new product's name.
	Name string `json:"name,omitempty"`
}

// ContractProductMatch suggests existing products for one charge, best first.
type ContractProductMatch struct {
	Status     types.ContractProductMatchStatus `json:"status"`
	ProductID  string                           `json:"product_id,omitempty"`
	Candidates []ContractProductCandidate       `json:"candidates"`
}

type ContractProductCandidate struct {
	ProductID   string                           `json:"product_id"`
	Name        string                           `json:"name"`
	LookupKey   string                           `json:"lookup_key"`
	Description string                           `json:"description,omitempty"`
	Reason      types.ContractProductMatchReason `json:"reason"`
}

// ContractReviewResponse is the reviewer's working copy of the contract terms. Before the first save it
// is the extraction itself.
type ContractReviewResponse struct {
	ContractID string             `json:"contract_id"`
	Result     *extraction.Result `json:"result"`
	Confirmed  []string           `json:"confirmed"`
	Edited     []string           `json:"edited"`
	// Customer is the saved choice, else the likeliest match, else a new customer.
	Customer *ContractReviewCustomer `json:"customer,omitempty"`
	// Products holds the choices by charge path: saved, else the clear match, else new; an uncertain match has none.
	Products map[string]ContractReviewProduct `json:"products"`
	// ProductMatches suggests existing products for every charge, by charge path.
	ProductMatches map[string]*ContractProductMatch `json:"product_matches"`
	// Promises are the performance obligations: the saved ones, or one per charge until saved.
	Promises []ContractReviewPromise `json:"promises"`
	// SuggestedPromises are Ferry AI's promises, one per charge, whatever has been saved.
	SuggestedPromises []ContractReviewPromise `json:"suggested_promises"`
	// Revenue has one line per billed product: Ferry AI's, with the reviewer's changes from the revenue step.
	Revenue []ContractReviewPromise `json:"revenue"`
	// Checks are what does not add up across the contract.
	Checks []ContractReviewCheck `json:"checks"`
}

// ContractReviewCheck is one thing to check on a review step, e.g. charges that do not come to the contract value.
type ContractReviewCheck struct {
	Step    types.ContractReviewStep `json:"step"`
	Path    string                   `json:"path"`
	Message string                   `json:"message"`
}

// ContractValidationsResponse is what stops a reviewed contract from being created; empty when nothing does.
type ContractValidationsResponse struct {
	Validations []ContractValidation `json:"validations"`
}

// ContractSchedulesResponse is what a reviewed contract invoices, recognizes and adds to ARR, excluding tax. Both
// lists are empty until its term, prices and invoice frequencies are complete.
type ContractSchedulesResponse struct {
	Invoices        []*ContractScheduleInvoice `json:"invoices"`
	Months          []*ContractScheduleMonth   `json:"months"`
	InvoicedTotal   decimal.Decimal            `json:"invoiced_total" swaggertype:"string"`
	RecognizedTotal decimal.Decimal            `json:"recognized_total" swaggertype:"string"`
}

type ContractScheduleInvoice struct {
	Date  string                 `json:"date" format:"date"`
	Total decimal.Decimal        `json:"total" swaggertype:"string"`
	Lines []ContractScheduleLine `json:"lines"`
}

type ContractScheduleLine struct {
	// Source is the product's path in the review, e.g. charges[0].
	Source      string `json:"source"`
	PeriodStart string `json:"period_start" format:"date"`
	// PeriodEnd is the last day the line covers.
	PeriodEnd string          `json:"period_end" format:"date"`
	Amount    decimal.Decimal `json:"amount" swaggertype:"string"`
}

type ContractScheduleMonth struct {
	Period     string          `json:"period"` // YYYY-MM
	Invoiced   decimal.Decimal `json:"invoiced" swaggertype:"string"`
	Recognized decimal.Decimal `json:"recognized" swaggertype:"string"`
	ARR        decimal.Decimal `json:"arr" swaggertype:"string"`
	// Keyed like ContractScheduleLine.Source.
	InvoicedBySource   map[string]decimal.Decimal `json:"invoiced_by_source" swaggertype:"object,string"`
	RecognizedBySource map[string]decimal.Decimal `json:"recognized_by_source" swaggertype:"object,string"`
}

type ContractValidation struct {
	// Stage is the review stage that fixes it.
	Stage types.ContractReviewStep `json:"stage" swaggertype:"string" enums:"overview,products,invoicing,revenue"`
	// Type is needs_review for a value to confirm or change, or invalid for one creation would refuse.
	Type types.ContractValidationType `json:"type"`
	// Path is the term it is about, e.g. charges[0].amount, or the product, e.g. charges[0].
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (r *SaveContractReviewRequest) Validate() error {
	return validator.ValidateRequest(r)
}
