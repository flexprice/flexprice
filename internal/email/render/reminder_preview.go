package render

import "strings"

// SamplePaymentReminder uses the delivery renderer, with an explicitly illustrative invoice.
// Invoice-specific billing-entity branding, PDF availability and recipients are resolved at send time.
func SamplePaymentReminder(subject, body, merchant, contact string) (Content, error) {
	fill := strings.NewReplacer("{{customer}}", "Acme Analytics", "{{invoice}}", "INV-2026-0142", "{{amount}}", "$4,800.00", "{{due_date}}", "Nov 4, 2026", "{{days_overdue}}", "7", "{{pay_link}}", "https://example.invalid/invoice/INV-2026-0142")
	return PaymentReminder(fill.Replace(subject), Reminder{Merchant: merchant, ContactEmail: contact, Body: fill.Replace(body), ViewURL: "https://example.invalid/invoice/INV-2026-0142"})
}
