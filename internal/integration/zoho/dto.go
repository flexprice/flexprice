package zoho

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// ZohoAPIError represents a structured error returned by the Zoho Books API.
type ZohoAPIError struct {
	Code       int    `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"-"`
}

func (e *ZohoAPIError) Error() string {
	return fmt.Sprintf("zoho api error (code=%d, http=%d): %s", e.Code, e.HTTPStatus, e.Message)
}

func IsZohoErrorCode(err error, code int) bool {
	var zohoErr *ZohoAPIError
	if errors.As(err, &zohoErr) {
		return zohoErr.Code == code
	}
	return false
}

// IsZohoRequestRejected reports whether Zoho refused the request as invalid (HTTP 400).
// Retrying such a request cannot succeed.
func IsZohoRequestRejected(err error) bool {
	var zohoErr *ZohoAPIError
	return errors.As(err, &zohoErr) && zohoErr.HTTPStatus == http.StatusBadRequest
}

type ContactPerson struct {
	ContactPersonID  string `json:"contact_person_id,omitempty"`
	Salutation       string `json:"salutation"`
	FirstName        string `json:"first_name"`
	LastName         string `json:"last_name"`
	Email            string `json:"email"`
	Mobile           string `json:"mobile"`
	Designation      string `json:"designation"`
	Department       string `json:"department"`
	IsPrimaryContact bool   `json:"is_primary_contact,omitempty"`
}

type ContactAddress struct {
	Attention   string `json:"attention,omitempty"`
	Address     string `json:"address,omitempty"`
	Street2     string `json:"street2,omitempty"`
	City        string `json:"city,omitempty"`
	State       string `json:"state,omitempty"`
	Zip         string `json:"zip,omitempty"`
	Country     string `json:"country,omitempty"`
	CountryCode string `json:"country_code,omitempty"`
}

type ContactCreateRequest struct {
	ContactName     string          `json:"contact_name"`
	CompanyName     string          `json:"company_name,omitempty"`
	LegalName       string          `json:"legal_name,omitempty"`
	TraderName      string          `json:"trader_name,omitempty"`
	ContactType     string          `json:"contact_type,omitempty"`
	CustomerSubType string          `json:"customer_sub_type,omitempty"`
	BillingAddress  *ContactAddress `json:"billing_address,omitempty"`
	ShippingAddress *ContactAddress `json:"shipping_address,omitempty"`
	ContactPersons  []ContactPerson `json:"contact_persons,omitempty"`
	// CurrencyID is set only on create; Zoho may reject changing it once the contact has transactions.
	CurrencyID string `json:"currency_id,omitempty"`

	// India (GST) edition fields. Omitted entirely for non-Indian contacts.
	GSTNo          string `json:"gst_no,omitempty"`
	PlaceOfContact string `json:"place_of_contact,omitempty"`
	PANNo          string `json:"pan_no,omitempty"`
}

// ContactUpdateRequest is the body for PUT /books/v3/contacts/{id}. Zoho replaces
// the contact wholesale, so this carries the same shape as the create request.
type ContactUpdateRequest = ContactCreateRequest

// booksCurrency is one entry of GET /books/v3/settings/currencies.
type booksCurrency struct {
	CurrencyID     string  `json:"currency_id"`
	CurrencyCode   string  `json:"currency_code"`
	IsBaseCurrency bool    `json:"is_base_currency"`
	ExchangeRate   float64 `json:"exchange_rate"`
}

type ContactResponse struct {
	ContactID      string          `json:"contact_id"`
	ContactName    string          `json:"contact_name,omitempty"`
	Email          string          `json:"email,omitempty"`
	PrimaryContact string          `json:"primary_contact_id,omitempty"`
	CurrencyCode   string          `json:"currency_code,omitempty"`
	ContactPersons []ContactPerson `json:"contact_persons,omitempty"`
}

type ItemCreateRequest struct {
	Name           string  `json:"name"`
	Rate           float64 `json:"rate"`
	Description    string  `json:"description,omitempty"`
	ProductType    string  `json:"product_type,omitempty"`
	ItemType       string  `json:"item_type,omitempty"`
	SKU            string  `json:"sku,omitempty"`
	TaxID          string  `json:"tax_id,omitempty"`
	IsTaxable      *bool   `json:"is_taxable,omitempty"`
	TaxExemptionID string  `json:"tax_exemption_id,omitempty"`
	// HSNOrSAC classifies the service for Indian GST. Ignored by non-India orgs.
	HSNOrSAC string `json:"hsn_or_sac,omitempty"`
}

type ItemResponse struct {
	ItemID string  `json:"item_id"`
	Name   string  `json:"name"`
	Status string  `json:"status,omitempty"`
	Rate   float64 `json:"rate,omitempty"`
}

type CreateItemResponse struct {
	Item *ItemResponse `json:"item"`
}

type SearchItemsResponse struct {
	Items []ItemResponse `json:"items"`
}

type ZohoErrorResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type InvoiceLineItem struct {
	ItemID         string          `json:"item_id,omitempty"`
	Name           string          `json:"name,omitempty"`
	Description    string          `json:"description,omitempty"`
	Rate           decimal.Decimal `json:"rate"`
	Quantity       decimal.Decimal `json:"quantity"`
	Discount       decimal.Decimal `json:"discount,omitzero"`
	TaxID          string          `json:"tax_id,omitempty"`
	TaxExemptionID string          `json:"tax_exemption_id,omitempty"`
	HSNOrSAC       string          `json:"hsn_or_sac,omitempty"`
}

// CustomField carries a Zoho custom field value. The field must already exist in
// the Zoho org; its ID comes from the connection's sync config.
type CustomField struct {
	CustomFieldID string `json:"customfield_id,omitempty"`
	APIName       string `json:"api_name,omitempty"`
	Value         string `json:"value"`
}

// apiNamePrefix marks a configured reference as an api_name rather than a numeric
// customfield_id. Zoho generates these as "cf_<label_slug>".
const apiNamePrefix = "cf_"

// Zoho caps reference_number at 100 characters.
const maxZohoReferenceNumberLen = 100

func NewCustomField(ref, value string) CustomField {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, apiNamePrefix) {
		return CustomField{APIName: ref, Value: value}
	}

	return CustomField{CustomFieldID: ref, Value: value}
}

type InvoiceCreateRequest struct {
	CustomerID          string            `json:"customer_id"`
	CurrencyID          string            `json:"currency_id,omitempty"`
	ExchangeRate        float64           `json:"exchange_rate,omitempty"`
	Date                string            `json:"date,omitempty"`
	DueDate             string            `json:"due_date,omitempty"`
	PaymentTerms        *int              `json:"payment_terms,omitempty"`
	PaymentTermsLabel   string            `json:"payment_terms_label,omitempty"`
	ReferenceNumber     string            `json:"reference_number,omitempty"`
	Notes               string            `json:"notes,omitempty"`
	Terms               string            `json:"terms,omitempty"`
	LineItems           []InvoiceLineItem `json:"line_items"`
	Adjustment          decimal.Decimal   `json:"adjustment,omitzero"`
	DiscountType        string            `json:"discount_type,omitempty"`
	IsDiscountBeforeTax bool              `json:"is_discount_before_tax,omitempty"`
	AccountID           string            `json:"account_id,omitempty"`

	// PlaceOfSupply is the GST state code the supply is made to. It drives Zoho's
	// IGST vs CGST/SGST split. Zoho falls back to the contact's place_of_contact
	// when omitted, but sending it pins the value at invoice time.
	PlaceOfSupply  string          `json:"place_of_supply,omitempty"`
	CustomFields   []CustomField   `json:"custom_fields,omitempty"`
	PaymentOptions *PaymentOptions `json:"payment_options,omitempty"`
}

// PaymentOptions lists the online payment gateways a Zoho invoice offers. A gateway shows on the
// invoice only when it is also set up under the Zoho org's Online Payments.
type PaymentOptions struct {
	PaymentGateways []PaymentGateway `json:"payment_gateways"`
}

type PaymentGateway struct {
	Configured  bool                     `json:"configured"`
	GatewayName types.ZohoPaymentGateway `json:"gateway_name"`
	// PayPal payment method (standard or adaptive), set only on the PayPal gateway.
	AdditionalField1 string `json:"additional_field1,omitempty"`
}

type InvoiceResponse struct {
	InvoiceID     string          `json:"invoice_id"`
	InvoiceNumber string          `json:"invoice_number"`
	Status        string          `json:"status,omitempty"`
	Total         decimal.Decimal `json:"total,omitempty"`
	CustomerID    string          `json:"customer_id,omitempty"`
	Balance       decimal.Decimal `json:"balance,omitempty"`
}

// Zoho Books invoice statuses, as returned by the API and sent on inbound webhooks.
const (
	InvoiceStatusDraft           = "draft"
	InvoiceStatusPendingApproval = "pending_approval"
	InvoiceStatusSent            = "sent"
	InvoiceStatusApproved        = "approved"
	InvoiceStatusUnpaid          = "unpaid"
	InvoiceStatusOverdue         = "overdue"
	InvoiceStatusViewed          = "viewed"
	InvoiceStatusRejected        = "rejected"
	InvoiceStatusPaid            = "paid"
	InvoiceStatusVoid            = "void"
	InvoiceStatusVoided          = "voided"
)

// NormalizeInvoiceStatus lowercases a Zoho status for comparison against the constants above.
func NormalizeInvoiceStatus(status string) string {
	return strings.ToLower(strings.TrimSpace(status))
}

// CustomerPaymentInvoiceApply links a recorded Zoho customer payment to an invoice it settles.
type CustomerPaymentInvoiceApply struct {
	invoiceID     string
	amountApplied decimal.Decimal
}

// NewCustomerPaymentInvoiceApply builds a CustomerPaymentInvoiceApply for the given invoice and amount.
func NewCustomerPaymentInvoiceApply(invoiceID string, amountApplied decimal.Decimal) CustomerPaymentInvoiceApply {
	return CustomerPaymentInvoiceApply{invoiceID: invoiceID, amountApplied: amountApplied}
}

func (a CustomerPaymentInvoiceApply) InvoiceID() string { return a.invoiceID }

func (a CustomerPaymentInvoiceApply) AmountApplied() decimal.Decimal { return a.amountApplied }

func (a CustomerPaymentInvoiceApply) MarshalJSON() ([]byte, error) {
	return json.Marshal(customerPaymentInvoiceApplyWire{
		InvoiceID:     a.invoiceID,
		AmountApplied: a.amountApplied,
	})
}

func (a *CustomerPaymentInvoiceApply) UnmarshalJSON(data []byte) error {
	var wire customerPaymentInvoiceApplyWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	a.invoiceID = wire.InvoiceID
	a.amountApplied = wire.AmountApplied
	return nil
}

type customerPaymentInvoiceApplyWire struct {
	InvoiceID     string          `json:"invoice_id"`
	AmountApplied decimal.Decimal `json:"amount_applied"`
}

// CustomerPaymentCreateParams are the inputs for NewCustomerPaymentCreateRequest.
type CustomerPaymentCreateParams struct {
	CustomerID  string
	PaymentMode string
	Amount      decimal.Decimal
	Date        string
	Invoices    []CustomerPaymentInvoiceApply
	// AccountID is Zoho's "Deposit To" chart-of-accounts id. Empty omits the field, leaving
	// Zoho's Undeposited Funds default.
	AccountID string
	// ReferenceNumber is the gateway payment id that settled the invoice. Empty omits the field.
	ReferenceNumber string
}

// CustomerPaymentCreateRequest is the body for POST /books/v3/customerpayments.
type CustomerPaymentCreateRequest struct {
	customerID      string
	paymentMode     string
	amount          decimal.Decimal
	date            string
	invoices        []CustomerPaymentInvoiceApply
	accountID       string
	referenceNumber string
}

// NewCustomerPaymentCreateRequest builds the request body for recording a Zoho customer payment.
func NewCustomerPaymentCreateRequest(params CustomerPaymentCreateParams) *CustomerPaymentCreateRequest {
	reference := strings.TrimSpace(params.ReferenceNumber)
	if len(reference) > maxZohoReferenceNumberLen {
		reference = reference[:maxZohoReferenceNumberLen]
	}

	return &CustomerPaymentCreateRequest{
		customerID:      params.CustomerID,
		paymentMode:     params.PaymentMode,
		amount:          params.Amount,
		date:            params.Date,
		invoices:        params.Invoices,
		accountID:       strings.TrimSpace(params.AccountID),
		referenceNumber: reference,
	}
}

func (r *CustomerPaymentCreateRequest) CustomerID() string {
	if r == nil {
		return ""
	}
	return r.customerID
}

func (r *CustomerPaymentCreateRequest) PaymentMode() string {
	if r == nil {
		return ""
	}
	return r.paymentMode
}

func (r *CustomerPaymentCreateRequest) Amount() decimal.Decimal {
	if r == nil {
		return decimal.Zero
	}
	return r.amount
}

func (r *CustomerPaymentCreateRequest) Date() string {
	if r == nil {
		return ""
	}
	return r.date
}

func (r *CustomerPaymentCreateRequest) Invoices() []CustomerPaymentInvoiceApply {
	if r == nil {
		return nil
	}
	return r.invoices
}

func (r *CustomerPaymentCreateRequest) AccountID() string {
	if r == nil {
		return ""
	}
	return r.accountID
}

func (r *CustomerPaymentCreateRequest) ReferenceNumber() string {
	if r == nil {
		return ""
	}
	return r.referenceNumber
}

func (r *CustomerPaymentCreateRequest) MarshalJSON() ([]byte, error) {
	if r == nil {
		return []byte("null"), nil
	}
	return json.Marshal(customerPaymentCreateRequestWire{
		CustomerID:      r.customerID,
		PaymentMode:     r.paymentMode,
		Amount:          r.amount,
		Date:            r.date,
		Invoices:        r.invoices,
		AccountID:       r.accountID,
		ReferenceNumber: r.referenceNumber,
	})
}

func (r *CustomerPaymentCreateRequest) UnmarshalJSON(data []byte) error {
	var wire customerPaymentCreateRequestWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.customerID = wire.CustomerID
	r.paymentMode = wire.PaymentMode
	r.amount = wire.Amount
	r.date = wire.Date
	r.invoices = wire.Invoices
	r.accountID = wire.AccountID
	r.referenceNumber = wire.ReferenceNumber
	return nil
}

type customerPaymentCreateRequestWire struct {
	CustomerID      string                        `json:"customer_id"`
	PaymentMode     string                        `json:"payment_mode"`
	Amount          decimal.Decimal               `json:"amount"`
	Date            string                        `json:"date"`
	Invoices        []CustomerPaymentInvoiceApply `json:"invoices"`
	AccountID       string                        `json:"account_id,omitempty"`
	ReferenceNumber string                        `json:"reference_number,omitempty"`
}

// CustomerPaymentResponse is the response from POST /books/v3/customerpayments.
type CustomerPaymentResponse struct {
	paymentID string
}

// NewCustomerPaymentResponse builds a CustomerPaymentResponse for the given Zoho payment ID.
func NewCustomerPaymentResponse(paymentID string) *CustomerPaymentResponse {
	return &CustomerPaymentResponse{paymentID: paymentID}
}

func (r *CustomerPaymentResponse) PaymentID() string {
	if r == nil {
		return ""
	}
	return r.paymentID
}

func (r *CustomerPaymentResponse) MarshalJSON() ([]byte, error) {
	if r == nil {
		return []byte("null"), nil
	}
	return json.Marshal(customerPaymentResponseWire{PaymentID: r.paymentID})
}

func (r *CustomerPaymentResponse) UnmarshalJSON(data []byte) error {
	var wire customerPaymentResponseWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.paymentID = wire.PaymentID
	return nil
}

type customerPaymentResponseWire struct {
	PaymentID string `json:"payment_id"`
}

type ZohoInvoiceSyncRequest struct {
	InvoiceID string `json:"invoice_id"`
	// Resync updates the Zoho invoice when one is already mapped.
	Resync bool `json:"resync"`
}

type ZohoInvoiceSyncResponse struct {
	ZohoInvoiceID string          `json:"zoho_invoice_id"`
	Status        string          `json:"status"`
	Total         decimal.Decimal `json:"total"`
	Currency      string          `json:"currency"`
}

// Tax DTOs

type TaxResponse struct {
	TaxID            string  `json:"tax_id"`
	TaxName          string  `json:"tax_name"`
	TaxPercentage    float64 `json:"tax_percentage"`
	TaxType          string  `json:"tax_type"`
	TaxFactor        string  `json:"tax_factor,omitempty"`
	TaxAuthorityID   string  `json:"tax_authority_id,omitempty"`
	TaxAuthorityName string  `json:"tax_authority_name,omitempty"`
	IsValueAdded     bool    `json:"is_value_added"`
	IsDefaultTax     bool    `json:"is_default_tax"`
	IsEditable       bool    `json:"is_editable"`
	TaxSpecificType  string  `json:"tax_specific_type,omitempty"`
}

type PageContext struct {
	Page          int    `json:"page"`
	PerPage       int    `json:"per_page"`
	HasMorePage   bool   `json:"has_more_page"`
	ReportName    string `json:"report_name,omitempty"`
	AppliedFilter string `json:"applied_filter,omitempty"`
	SortColumn    string `json:"sort_column,omitempty"`
	SortOrder     string `json:"sort_order,omitempty"`
}

type ListTaxesResponse struct {
	Taxes       []TaxResponse `json:"taxes"`
	PageContext PageContext   `json:"page_context"`
}

type TaxExemptionResponse struct {
	TaxExemption *TaxExemption `json:"tax_exemption"`
}

type ListTaxExemptionsResponse struct {
	TaxExemptions []TaxExemption `json:"tax_exemptions"`
}

type TaxExemption struct {
	TaxExemptionID   string `json:"tax_exemption_id,omitempty"`
	TaxExemptionCode string `json:"tax_exemption_code"`
	Description      string `json:"description,omitempty"`
	Type             string `json:"type"`
}

type CreateTaxExemptionRequest struct {
	TaxExemptionCode string `json:"tax_exemption_code"`
	Description      string `json:"description,omitempty"`
	Type             string `json:"type"`
}

// CreditNoteCreateRequest is the body for POST /books/v3/creditnotes.
type CreditNoteCreateRequest struct {
	CustomerID      string               `json:"customer_id"`
	Date            string               `json:"date"`
	IsDraft         bool                 `json:"is_draft"`
	CurrencyID      string               `json:"currency_id,omitempty"`
	ExchangeRate    float64              `json:"exchange_rate,omitempty"`
	ReferenceNumber string               `json:"reference_number,omitempty"`
	LineItems       []CreditNoteLineItem `json:"line_items"`
}

// CreditNoteLineItem credits the Zoho item of one invoice line.
type CreditNoteLineItem struct {
	ItemID    string          `json:"item_id,omitempty"`
	InvoiceID string          `json:"invoice_id"`
	Name      string          `json:"name,omitempty"`
	Rate      decimal.Decimal `json:"rate"`
	Quantity  decimal.Decimal `json:"quantity"`
}

type CreditNoteResponse struct {
	CreditNoteID     string          `json:"creditnote_id"`
	CreditNoteNumber string          `json:"creditnote_number,omitempty"`
	Status           string          `json:"status,omitempty"`
	Total            decimal.Decimal `json:"total,omitempty"`
	Balance          decimal.Decimal `json:"balance,omitempty"`
}

// CreditNoteRefundRequest is the body for POST /books/v3/creditnotes/{id}/refunds.
type CreditNoteRefundRequest struct {
	Date            string          `json:"date"`
	RefundMode      string          `json:"refund_mode,omitempty"`
	Amount          decimal.Decimal `json:"amount"`
	ExchangeRate    float64         `json:"exchange_rate,omitempty"`
	FromAccountID   string          `json:"from_account_id,omitempty"`
	ReferenceNumber string          `json:"reference_number,omitempty"`
}

type CreditNoteRefundResponse struct {
	CreditNoteRefundID string `json:"creditnote_refund_id"`
}

// CreditNoteApplyRequest is the body for POST /books/v3/creditnotes/{id}/invoices.
type CreditNoteApplyRequest struct {
	Invoices []CreditNoteInvoiceApply `json:"invoices"`
}

type CreditNoteInvoiceApply struct {
	InvoiceID     string          `json:"invoice_id"`
	AmountApplied decimal.Decimal `json:"amount_applied"`
}

// InvoiceCreditApplied is one credit note applied to an invoice, from GET /books/v3/invoices/{id}/creditsapplied.
type InvoiceCreditApplied struct {
	CreditNoteID         string          `json:"creditnote_id"`
	CreditNotesInvoiceID string          `json:"creditnotes_invoice_id"`
	AmountApplied        decimal.Decimal `json:"amount_applied"`
}
