package extraction

import "github.com/flexprice/flexprice/internal/types"

type ExtractRequest struct {
	FileName  string
	MediaType string
	Data      []byte
	Model     string
}

type Term struct {
	Value      string   `json:"value"`
	Confidence int      `json:"confidence"`
	Page       int      `json:"page"`
	Quote      string   `json:"quote"`
	Options    []string `json:"options"`
	Note       string   `json:"note"`
	Boxes      []Box    `json:"boxes,omitempty"`
	Derived    bool     `json:"derived,omitempty"`
}

type Box struct {
	Page   int     `json:"page"`
	Left   float64 `json:"left"`
	Top    float64 `json:"top"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

func (t Term) IsSet() bool { return t.Value != "" }

type Extraction struct {
	SchemaVersion int     `json:"schema_version"`
	Result        *Result `json:"result"`
	Model         string  `json:"model"`
	JobID         string  `json:"job_id,omitempty"`
	Usage         *Usage  `json:"usage"`
}

type Usage struct {
	Pages           int      `json:"pages"`
	Fields          int      `json:"fields"`
	Credits         *float64 `json:"credits,omitempty"`
	DurationSeconds float64  `json:"duration_seconds"`
}

type Result struct {
	Documents     []Document     `json:"documents"`
	ContractType  Term           `json:"contract_type"`
	ContractName  Term           `json:"contract_name"`
	ContractValue Term           `json:"contract_value"`
	Customer      Customer       `json:"customer"`
	Term          ContractTerm   `json:"term"`
	Billing       Billing        `json:"billing"`
	Charges       []Charge       `json:"charges"`
	Commitments   []Commitment   `json:"commitments"`
	Credits       []Credit       `json:"credits"`
	Doubts        []string       `json:"doubts"`
	CustomerMatch *CustomerMatch `json:"customer_match,omitempty"`
	Derived       *Derived       `json:"derived,omitempty"`
	ToCheck       *ToCheck       `json:"to_check,omitempty"`
}

type Document struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	PageStart int    `json:"page_start"`
	PageEnd   int    `json:"page_end"`
}

type Customer struct {
	LegalName Term `json:"legal_name"`
	Address
	// BillingAddress is the address parts on one line, kept for the portal that still reads it.
	BillingAddress Term `json:"billing_address"` // TODO(FLE-3155): remove once the portal reads the parts.
	PrimaryContact Term `json:"primary_contact"`
	BillingEmail   Term `json:"billing_email"`
}

// Address has the fields and JSON names of dto.Address, each as a cited term.
type Address struct {
	Line1      Term `json:"address_line1"`
	Line2      Term `json:"address_line2"`
	City       Term `json:"address_city"`
	State      Term `json:"address_state"`
	PostalCode Term `json:"address_postal_code"`
	// Country is a two-letter ISO 3166-1 code.
	Country Term `json:"address_country"`
}

type ContractTerm struct {
	SignedDate         Term `json:"signed_date"`
	EffectiveDate      Term `json:"effective_date"`
	TermMonths         Term `json:"term_months"`
	EndDate            Term `json:"end_date"`
	AutoRenew          Term `json:"auto_renew"`
	RenewalTermMonths  Term `json:"renewal_term_months"`
	NoticeDays         Term `json:"notice_days"`
	RenewalPriceChange Term `json:"renewal_price_change"`
	Cancellation       Term `json:"cancellation"`
}

type Billing struct {
	Structure    Term `json:"structure"`
	Currency     Term `json:"currency"`
	InvoiceDay   Term `json:"invoice_day"`
	PaymentTerms Term `json:"payment_terms"`
	LateFee      Term `json:"late_fee"`
	Tax          Term `json:"tax"`
}

type Charge struct {
	Kind   types.ContractChargeKind `json:"kind" swaggertype:"string"`
	Name   Term                     `json:"name"`
	Amount Term                     `json:"amount"`
	// ListAmount is the struck-out price the amount replaces.
	ListAmount Term `json:"list_amount"`
	// Waived marks a zero amount the contract says is waived.
	Waived             bool   `json:"waived"`
	AmountPeriod       Term   `json:"amount_period"`
	BillingPeriod      Term   `json:"billing_period"`
	BillingTiming      Term   `json:"billing_timing"`
	IncludedQuantity   Term   `json:"included_quantity"`
	Unit               Term   `json:"unit"`
	Tiers              []Tier `json:"tiers"`
	Trigger            Term   `json:"trigger"`
	RevenueRecognition Term   `json:"revenue_recognition"`
	// PromiseName is what the customer is promised for the charge.
	PromiseName Term `json:"promise_name"`
	// ServiceStart, ServiceEnd and ServiceMonths bound a recurring charge's service; DeliveryDate is when a
	// one-time charge is delivered.
	ServiceStart  Term `json:"service_start"`
	ServiceEnd    Term `json:"service_end"`
	ServiceMonths Term `json:"service_months"`
	DeliveryDate  Term `json:"delivery_date"`
	// Added marks a charge the reviewer added; Removed one the reviewer took out. Set on the review only.
	Added   bool `json:"added,omitempty"`
	Removed bool `json:"removed,omitempty"`
}

type Tier struct {
	UpTo       string `json:"up_to"`
	UnitAmount string `json:"unit_amount"`
	FlatAmount string `json:"flat_amount"`
}

type Commitment struct {
	Amount    Term `json:"amount"`
	Period    Term `json:"period"`
	Covers    Term `json:"covers"`
	Shortfall Term `json:"shortfall"`
}

type Credit struct {
	Amount Term `json:"amount"`
	Kind   Term `json:"kind"`
	Expiry Term `json:"expiry"`
}

type CustomerMatch struct {
	Status     string           `json:"status"`
	CustomerID string           `json:"customer_id,omitempty"`
	Name       string           `json:"name,omitempty"`
	Confidence int              `json:"confidence,omitempty"`
	MatchedOn  []string         `json:"matched_on,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Candidates []MatchCandidate `json:"candidates,omitempty"`
	Model      string           `json:"model,omitempty"`
	Steps      int              `json:"steps,omitempty"`
}

type MatchCandidate struct {
	CustomerID string   `json:"customer_id"`
	Name       string   `json:"name"`
	Email      string   `json:"email,omitempty"`
	Confidence int      `json:"confidence"`
	MatchedOn  []string `json:"matched_on,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

type Derived struct {
	EndDate          Term              `json:"end_date"`
	NoticeDeadline   Term              `json:"notice_deadline"`
	InvoiceSchedules []InvoiceSchedule `json:"invoice_schedules"`
}

type InvoiceSchedule struct {
	ChargeIndex      int    `json:"charge_index"`
	ChargeName       string `json:"charge_name"`
	AmountPerInvoice string `json:"amount_per_invoice"`
	// TotalAmount is what the charge bills over the whole term, rounded to the currency.
	TotalAmount string   `json:"total_amount"`
	Dates       []string `json:"dates"`
}

type ToCheck struct {
	Total    int `json:"total"`
	Overview int `json:"overview"`
	Customer int `json:"customer"`
	Charges  int `json:"charges"`
	Promises int `json:"promises"`
	Terms    int `json:"terms"`
}
