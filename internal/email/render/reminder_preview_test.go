package render

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSamplePaymentReminderUsesDeliveryRenderer(t *testing.T) {
	got, err := SamplePaymentReminder("Invoice {{invoice}}\r\nReminder", "Hi {{customer}},\n\nPay {{amount}}.\n<script>alert(1)</script>", "Acme Billing", "help@acme.test")
	require.NoError(t, err)
	want, err := PaymentReminder("Invoice INV-2026-0142\r\nReminder", Reminder{Merchant: "Acme Billing", ContactEmail: "help@acme.test", Body: "Hi Acme Analytics,\n\nPay $4,800.00.\n<script>alert(1)</script>", ViewURL: "https://example.invalid/invoice/INV-2026-0142"})
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Contains(t, got.HTML, "View invoice")
	require.Contains(t, got.HTML, "Powered by")
	require.Contains(t, got.HTML, "&lt;script&gt;")
	require.NotContains(t, got.HTML, "<script>")
	require.Equal(t, "Invoice INV-2026-0142 Reminder", got.Subject)
}
