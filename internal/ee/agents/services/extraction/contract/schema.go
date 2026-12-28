package contract

import (
	"encoding/json"

	"github.com/flexprice/flexprice/internal/types"
)

func (s *ContractExtractionService) responseSchema() json.RawMessage {
	b, err := json.Marshal(s.buildSchema())
	if err != nil {
		panic(err)
	}
	return b
}

func (s *ContractExtractionService) buildSchema() map[string]any {
	return s.object(map[string]any{
		"documents": s.array(s.object(map[string]any{
			"type":       s.enumString("Kind of document", documentTypes...),
			"title":      s.str("Title as printed"),
			"page_start": s.integer("First page of this document, 1-based"),
			"page_end":   s.integer("Last page of this document, 1-based"),
		})),
		"contract_type":  s.enumString("What this contract does", contractTypes...),
		"contract_value": s.str("Total value of the fixed fees over the initial term, as a plain decimal"),
		"customer": s.object(map[string]any{
			"legal_name":          s.str("Legal name of the party being billed, never the provider"),
			"address_line1":       s.str("Customer's billing or registered address: street and number only"),
			"address_line2":       s.str("Suite, floor, unit or building of that address"),
			"address_city":        s.str("City of that address"),
			"address_state":       s.str("State, province or region of that address, as written"),
			"address_postal_code": s.str("Postal or ZIP code of that address"),
			"address_country":     s.str("Country of that address as a two-letter ISO 3166-1 code, e.g. US"),
			"primary_contact":     s.str("Customer's primary or signing contact"),
			"billing_email":       s.str("Email address invoices go to"),
		}),
		"term": s.object(map[string]any{
			"signed_date":          s.str("Date signed, YYYY-MM-DD"),
			"effective_date":       s.str("Date the term starts, YYYY-MM-DD"),
			"term_months":          s.str("Initial term in whole months"),
			"end_date":             s.str("Last day of the initial term, YYYY-MM-DD, only when stated"),
			"auto_renew":           s.enumString("Whether the contract renews automatically", "true", "false"),
			"renewal_term_months":  s.str("Length of each renewal in whole months"),
			"notice_days":          s.str("Days of notice needed to stop renewal"),
			"renewal_price_change": s.str("How prices may change at renewal"),
			"cancellation":         s.str("When and how either party may terminate"),
		}),
		"billing": s.object(map[string]any{
			"structure":     s.str("Overall billing structure, e.g. platform fee plus usage"),
			"currency":      s.str("ISO 4217 currency code"),
			"invoice_day":   s.str("When in each period invoices are issued"),
			"payment_terms": s.str(`Days after the invoice date it falls due, written "<days> NET" with days from 1 to 365 (e.g. "30 NET"), or DUE_ON_RECEIPT, END_OF_MONTH or END_OF_NEXT_MONTH; empty for any other kind of terms`),
			"late_fee":      s.str("Interest or fee on late payment"),
			"tax":           s.str("Who pays which taxes"),
		}),
		"charges": s.array(s.object(map[string]any{
			"kind":                s.enumString("Kind of charge", string(types.ContractChargeKindRecurringFixed), string(types.ContractChargeKindOneTime)),
			"name":                s.str("Name of the charge as written"),
			"amount":              s.str("Fee as a plain decimal, 0 if waived"),
			"list_amount":         s.str("Original price that is struck through or discounted from, as a plain decimal, for the same period as amount; empty when there is none"),
			"waived":              map[string]any{"type": "boolean", "description": "true only when the contract says this fee is waived; false for a fee that is merely zero, free or included"},
			"amount_period":       s.enumString("Period the fee is quoted for", billingPeriods...),
			"billing_period":      s.enumString("How often it is invoiced", billingPeriods...),
			"billing_timing":      s.enumString("Invoiced in advance or in arrears; empty unless the contract says", billingTimings...),
			"trigger":             s.str("Event that bills a one-time charge, e.g. go-live"),
			"revenue_recognition": s.str("Short hint: evenly over the term, as used, or at a milestone"),
			"service_start":       s.str("Recurring charge: first day of service, YYYY-MM-DD"),
			"service_end":         s.str("Recurring charge: last day of service, YYYY-MM-DD"),
			"service_months":      s.str("Recurring charge: how many whole months its service runs, when stated as a duration"),
			"promise_name":        s.str("What the customer is promised for this charge, in a few words, e.g. Platform access"),
			"delivery_date":       s.str("One-time charge: date it is delivered or completed, YYYY-MM-DD"),
		})),
		"credits": s.array(s.object(map[string]any{
			"amount": s.str("Credit amount as a plain decimal"),
			"kind":   s.str("onboarding, promotional or SLA"),
			"expiry": s.str("Expiry date, YYYY-MM-DD"),
		})),
		"doubts": s.array(s.str("Something a reviewer should know")),
	})
}

func (s *ContractExtractionService) object(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props}
}

func (s *ContractExtractionService) array(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

func (s *ContractExtractionService) str(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func (s *ContractExtractionService) integer(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

func (s *ContractExtractionService) enumString(description string, values ...string) map[string]any {
	return map[string]any{"type": "string", "description": description, "enum": values}
}
