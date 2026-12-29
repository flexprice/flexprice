package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
)

// noCollections is a CollectionsHook with nothing to update, for tests to override parts of.
type noCollections struct{}

func (noCollections) CloseSettledInvoiceThreads(context.Context, *invoice.Invoice) error { return nil }

func (noCollections) SweepMailboxReplies(context.Context) {}

func (noCollections) ReconcileMailboxThread(context.Context, string) error { return nil }

func (noCollections) AwaitingReplySince(context.Context, string, time.Time) (bool, error) {
	return false, nil
}

func (noCollections) OpenMailboxThread(context.Context, *emailthread.EmailThread) (string, error) {
	return "", nil
}

func (noCollections) SupersedeMailboxCopy(context.Context, string, string, string) error { return nil }

func (noCollections) RecomputeReplyState(context.Context, string, string) error { return nil }
