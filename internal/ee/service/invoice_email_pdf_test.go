package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/email/render"
	"github.com/stretchr/testify/require"
)

func TestAttachPDFFrom_OversizedPDF(t *testing.T) {
	ctx := context.Background()
	store := newFakeImportStorage()
	store.put("t/inv.pdf", make([]byte, 10))
	src := &invoicePDFSource{store: store, key: "t/inv.pdf"}

	t.Run("links the stored PDF when there is no hosted invoice page", func(t *testing.T) {
		view := &render.Invoice{Number: "INV-1"}
		composed := &composedEmail{metadata: map[string]string{}}
		require.NoError(t, attachPDFFrom(ctx, src, &invoice.Invoice{}, view, composed, 5))
		require.Equal(t, "https://fake/t/inv.pdf", view.PDFURL)
		require.Empty(t, composed.attachments)
		require.False(t, view.PDFAttached)
		require.Equal(t, emailPDFTooLarge, composed.metadata[emailMetaPDF])
	})

	t.Run("relies on the hosted invoice page when there is one", func(t *testing.T) {
		view := &render.Invoice{Number: "INV-1", ViewURL: "https://pay.example.com/inv"}
		composed := &composedEmail{metadata: map[string]string{}}
		require.NoError(t, attachPDFFrom(ctx, src, &invoice.Invoice{}, view, composed, 5))
		require.Empty(t, view.PDFURL)
		require.Empty(t, composed.attachments)
	})

	t.Run("links even a small PDF when the email is too large to carry it", func(t *testing.T) {
		view := &render.Invoice{Number: "INV-1"}
		composed := &composedEmail{metadata: map[string]string{}}
		require.NoError(t, attachPDFFrom(ctx, src, &invoice.Invoice{}, view, composed, 0))
		require.Empty(t, composed.attachments)
		require.Equal(t, "https://fake/t/inv.pdf", view.PDFURL)
	})

	t.Run("attaches a PDF under the cap", func(t *testing.T) {
		view := &render.Invoice{Number: "INV-1"}
		composed := &composedEmail{metadata: map[string]string{}}
		require.NoError(t, attachPDFFrom(ctx, src, &invoice.Invoice{}, view, composed, 100))
		require.Len(t, composed.attachments, 1)
		require.Empty(t, view.PDFURL)
		require.True(t, view.PDFAttached)
	})
}
