package recognition

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/customer"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainRecognition "github.com/flexprice/flexprice/internal/domain/recognition"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	journalRepo "github.com/flexprice/flexprice/internal/repository/journal"
	"github.com/flexprice/flexprice/internal/types"
)

type RecognizerKind string

const (
	RecognizerKindContract RecognizerKind = "contract"
	RecognizerKindInvoice  RecognizerKind = "invoice"
)

// errBillingPending fails a unit whose invoice or credit note entries are not posted yet, so it is retried rather than
// recognized from incomplete billing.
var errBillingPending = ierr.NewError("billing entries are not posted yet").
	WithHint("Recognition retries once the invoice and credit note entries are posted").
	Mark(ierr.ErrInvalidOperation)

type ForecastFilter struct {
	Currency    string
	CustomerIDs []string
	ContractIDs []string
	// SubscriptionIDs keeps standalone subscriptions' invoices; contracts are not matched by subscription.
	SubscriptionIDs []string
}

type RecognizeOptions struct {
	OpenMonth       bool
	ExcludeStatuses []types.JournalEntryStatus
}

// Recognizer computes the recognition entries the journal is missing for one kind of unit; it never posts them.
type Recognizer interface {
	Kind() RecognizerKind
	Due(ctx context.Context, since, asOf time.Time, scope Scope) ([]string, error)
	Match(ctx context.Context, filter ForecastFilter) ([]string, error)
	Prepare(ctx context.Context, id string) error
	Recognize(ctx context.Context, id string, asOf time.Time, opts RecognizeOptions) ([]*domainJournal.Entry, error)
	ReplaceFilter(id string, statuses []types.JournalEntryStatus) *journalRepo.Filter
	LockKey(id string) string
}

type Scope = domainRecognition.Scope

type RecognitionCursor struct {
	EnvironmentID string         `json:"environment_id"`
	Kind          RecognizerKind `json:"kind"`
	UnitID        string         `json:"unit_id"`
}

type RecognizeRequest struct {
	ContractID string
	AsOf       time.Time
	DryRun     bool
}

type BackfillRequest struct {
	AsOf       time.Time
	Resume     *RecognitionCursor
	OnProgress func(RecognitionCursor)
}

type RecognitionRunRequest struct {
	Since         time.Time
	AsOf          time.Time
	TenantID      string
	EnvironmentID string
	Scope         Scope
	Resume        *RecognitionCursor
	OnProgress    func(RecognitionCursor)
}

type ForecastRequest struct {
	Filter ForecastFilter
	AsOf   time.Time
}

// RecalculateRequest recalculates the scope as of AsOf, after reposting the scope's missed billing. An AsOf in an
// earlier month recalculates only the months ended by it.
type RecalculateRequest struct {
	Scope Scope
	AsOf  time.Time
}

type RecognitionService interface {
	Recognize(ctx context.Context, req RecognizeRequest) ([]*domainJournal.Entry, error)
	RunRecognition(ctx context.Context, req RecognitionRunRequest) error
	Backfill(ctx context.Context, req BackfillRequest) error
	Forecast(ctx context.Context, req ForecastRequest) ([]*domainJournal.Entry, error)
	Recalculate(ctx context.Context, req RecalculateRequest) error
}

func entryStatusForDate(lastDay, openMonthStart time.Time) types.JournalEntryStatus {
	if !lastDay.Before(openMonthStart) {
		return types.JournalEntryStatusPreview
	}
	return types.JournalEntryStatusDraft
}

func isRecognitionEvent(t types.JournalEventType) bool {
	return t == types.JournalEventRevenueEarned || t == types.JournalEventRevenueOffset
}

type ContractRecognizer interface{ Recognizer }

type InvoiceRecognizer interface{ Recognizer }

// localMidnight is the local midnight of a month end, as the earning functions read it.
func localMidnight(monthEnd time.Time, loc *time.Location) time.Time {
	return time.Date(monthEnd.Year(), monthEnd.Month(), monthEnd.Day(), 0, 0, 0, 0, loc)
}

// timezones resolves the timezone a unit's months are counted in.
type timezones struct {
	subRepo      subscription.Repository
	customerRepo customer.Repository
}

// of is the subscription's timezone, else the customer's.
func (z timezones) of(ctx context.Context, customerID, subscriptionID string) (*time.Location, error) {
	if subscriptionID != "" {
		sub, err := z.subRepo.Get(ctx, subscriptionID)
		if err != nil {
			return nil, err
		}
		return types.LoadTimezone(sub.Timezone), nil
	}
	c, err := z.customerRepo.Get(ctx, customerID)
	if err != nil {
		return nil, err
	}
	return types.LoadTimezone(c.Timezone), nil
}
