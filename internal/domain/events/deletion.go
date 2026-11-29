package events

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// DeletionRequest is one customer's leg of a bulk event deletion: the fence
// invoice finalization reads, the window ingestion reads, and the outcome.
type DeletionRequest struct {
	ID            string `json:"id"`
	EnvironmentID string `json:"environment_id"`

	// RequestID is generated, shared by every row of one request, and stamped on
	// every audit row.
	RequestID string `json:"request_id"`

	ExternalCustomerID string    `json:"external_customer_id"`
	PeriodStart        time.Time `json:"period_start"`
	PeriodEnd          time.Time `json:"period_end"`

	DeletionStatus types.EventDeletionStatus `json:"deletion_status"`

	StartedAt     time.Time  `json:"started_at"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
	FailedAt      *time.Time `json:"failed_at,omitempty"`
	FailureReason *string    `json:"failure_reason,omitempty"`
	SkipPayload   bool       `json:"skip_payload"`

	NamedCustomerIDs []string `json:"named_customer_ids,omitempty"`
	MeterIDs         []string `json:"meter_ids,omitempty"`
	EventIDs         []string `json:"event_ids,omitempty"`

	Step               types.EventDeletionStep `json:"step,omitempty"`
	ClaimedAt          *time.Time              `json:"claimed_at,omitempty"`
	ManifestRecordedAt *time.Time              `json:"manifest_recorded_at,omitempty"`
	VerifiedAt         *time.Time              `json:"verified_at,omitempty"`
	RecheckedAt        *time.Time              `json:"rechecked_at,omitempty"`

	ManifestRows          uint64         `json:"manifest_rows"`
	DeletedEvents         uint64         `json:"deleted_events"`
	DeletedMeterUsageRows uint64         `json:"deleted_meter_usage_rows"`
	MutationAttempts      map[string]int `json:"mutation_attempts,omitempty"`
	Attempts              int            `json:"attempts"`
	LastError             *string        `json:"last_error,omitempty"`

	RecheckSurvivors  *uint64 `json:"recheck_survivors,omitempty"`
	RecheckReingested *uint64 `json:"recheck_reingested,omitempty"`

	types.BaseModel
}

// DeletionProgress sets only non-nil fields.
type DeletionProgress struct {
	Step                  *types.EventDeletionStep
	ManifestRecordedAt    *time.Time
	ManifestRows          *uint64
	DeletedEvents         *uint64
	DeletedMeterUsageRows *uint64
	MutationAttempts      map[string]int
	VerifiedAt            *time.Time
	RecheckedAt           *time.Time
	RecheckSurvivors      *uint64
	RecheckReingested     *uint64
	LastError             *string
	IncrementAttempts     bool
}

func DeletionRequestFromEnt(e *ent.EventDeletionRequest) *DeletionRequest {
	if e == nil {
		return nil
	}
	scope := lo.FromPtr(e.Scope)
	return &DeletionRequest{
		ID:                 e.ID,
		EnvironmentID:      e.EnvironmentID,
		RequestID:          e.RequestID,
		ExternalCustomerID: e.ExternalCustomerID,
		PeriodStart:        e.PeriodStart,
		PeriodEnd:          e.PeriodEnd,
		DeletionStatus:     e.DeletionStatus,
		StartedAt:          e.StartedAt,
		CompletedAt:        e.CompletedAt,
		FailedAt:           e.FailedAt,
		FailureReason:      e.FailureReason,
		SkipPayload:        e.SkipPayload,

		NamedCustomerIDs: scope.NamedCustomerIDs,
		MeterIDs:         scope.MeterIDs,
		EventIDs:         scope.EventIDs,

		Step:               e.Step,
		ClaimedAt:          e.ClaimedAt,
		ManifestRecordedAt: e.ManifestRecordedAt,
		VerifiedAt:         e.VerifiedAt,
		RecheckedAt:        e.RecheckedAt,

		ManifestRows:          e.ManifestRows,
		DeletedEvents:         e.DeletedEvents,
		DeletedMeterUsageRows: e.DeletedMeterUsageRows,
		MutationAttempts:      e.MutationAttempts,
		Attempts:              e.Attempts,
		LastError:             e.LastError,

		RecheckSurvivors:  e.RecheckSurvivors,
		RecheckReingested: e.RecheckReingested,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

func DeletionRequestListFromEnt(list []*ent.EventDeletionRequest) []*DeletionRequest {
	if list == nil {
		return nil
	}
	return lo.Map(list, func(item *ent.EventDeletionRequest, _ int) *DeletionRequest {
		return DeletionRequestFromEnt(item)
	})
}

// IncludesTimestamp reports whether ts falls in the half-open period being
// deleted. Nil-safe: a customer with no deletion running includes nothing.
func (r *DeletionRequest) IncludesTimestamp(ts time.Time) bool {
	if r == nil {
		return false
	}
	return !ts.Before(r.PeriodStart) && ts.Before(r.PeriodEnd)
}

// Validate checks the fields the state row cannot be written without. request_id
// is not among them: it comes from the context, not the caller.
func (r *DeletionRequest) Validate() error {
	if r.ExternalCustomerID == "" {
		return ierr.NewError("external_customer_id is required").
			WithHint("external_customer_id cannot be empty").
			Mark(ierr.ErrValidation)
	}
	if r.PeriodStart.IsZero() || r.PeriodEnd.IsZero() || !r.PeriodStart.Before(r.PeriodEnd) {
		return ierr.NewError("period_start must be before period_end").
			WithHint("Provide a period whose start is before its end").
			Mark(ierr.ErrValidation)
	}
	return r.DeletionStatus.Validate()
}

// DeletionStamp is what every audit row of one request carries. DeletedAt is one
// value for the whole request, so batches cannot disagree.
type DeletionStamp struct {
	RequestID   string
	DeletedBy   string
	DeletedAt   time.Time
	SkipPayload bool
}

// DeletionTargets is what the resolve step found in scope.
type DeletionTargets struct {
	// Metered are the events that produced meter_usage.
	Metered []string
	// Unmetered are the events that produced none. Empty for a feature-narrowed scope.
	Unmetered []string
	// MeterUsageRows counts the meter_usage rows behind Metered, which is what the
	// audit records and the delete removes.
	MeterUsageRows uint64
}

// StrandedMeters is the multi-meter guard's answer: matched events that also
// carry usage on a meter the request did not name.
type StrandedMeters struct {
	EventCount     uint64
	MetersInvolved []string
}

// DeletionRequestRepository is the Postgres state row for a deletion request.
type DeletionRequestRepository interface {
	// CreateBulk inserts one row per customer. Returns ierr.ErrAlreadyExists when
	// a deletion is already in progress for any of them.
	CreateBulk(ctx context.Context, requests []*DeletionRequest) error

	// ListAll returns every row matching the filter, without pagination.
	ListAll(ctx context.Context, filter *types.EventDeletionRequestFilter) ([]*DeletionRequest, error)

	// MarkTerminal closes the given rows. reason is empty for COMPLETED. Keyed on
	// row ids, not request_id, which is audit correlation and need not be unique.
	MarkTerminal(ctx context.Context, ids []string, status types.EventDeletionStatus, reason types.EventDeletionFailureReason) error

	// ListByRequestID returns all rows, any status.
	ListByRequestID(ctx context.Context, requestID string) ([]*DeletionRequest, error)

	// Claim takes all rows or none.
	Claim(ctx context.Context, requestID string, notBefore time.Time) (bool, error)

	// UpdateProgress applies to every request row.
	UpdateProgress(ctx context.Context, requestID string, progress *DeletionProgress) error
}

// MaxEventsPerRequest caps the id set one deletion request may resolve. The
// repository reads one row more than this, so the service reaches the refusal
// without materialising an unbounded result.
const MaxEventsPerRequest = 1_000_000

// DeletedEventsLogRepository is the ClickHouse side of a deletion: what is in
// scope, recording it, then deleting it. scope carries every dimension a deletion
// narrows on and builds the WHERE clause for both tables.
type DeletedEventsLogRepository interface {
	// ResolveEventIDs returns the ids in scope and the meter_usage rows behind them.
	ResolveEventIDs(ctx context.Context, scope *MeterUsageQueryParams) (*DeletionTargets, error)

	// FindStrandedMeters reports matched events carrying meter_usage on a meter
	// outside scope.MeterIDs. Empty for a scope that names no meter.
	FindStrandedMeters(ctx context.Context, scope *MeterUsageQueryParams, eventIDs []string) (*StrandedMeters, error)

	// RecordDeletedEvents writes deleted_events_logs for both id sets before
	// anything is deleted: one row per (event_id, meter_id) for metered, one
	// row with meter_id = '' and qty_total = 0 for unmetered.
	RecordDeletedEvents(ctx context.Context, scope *MeterUsageQueryParams, metered, unmetered []string, stamp DeletionStamp) error

	// DeleteMeterUsage issues one mutation and waits for it.
	DeleteMeterUsage(ctx context.Context, scope *MeterUsageQueryParams, eventIDs []string) error

	// DeleteEvents issues one mutation and waits for it.
	DeleteEvents(ctx context.Context, scope *MeterUsageQueryParams, eventIDs []string) error

	// CountTargets counts what the scope, the fold-in ids and the manifest of ref cover.
	CountTargets(ctx context.Context, scope *MeterUsageQueryParams, ref ManifestRef) (*DeletionCounts, error)

	// CountStrandedMeters is FindStrandedMeters without an id list.
	CountStrandedMeters(ctx context.Context, scope *MeterUsageQueryParams) (*StrandedMeters, error)

	// RecordManifest inserts in-scope pairs not yet recorded.
	RecordManifest(ctx context.Context, scope *MeterUsageQueryParams, stamp DeletionStamp) (uint64, error)

	// CountManifest is the smallest distinct pair count any replica holds.
	CountManifest(ctx context.Context, ref ManifestRef) (uint64, error)

	DeleteManifest(ctx context.Context, ref ManifestRef) error

	// SubmitDelete starts one mutation without waiting. marker lands in
	// system.mutations.command and identifies it.
	SubmitDelete(ctx context.Context, table DeletionTable, scope *MeterUsageQueryParams, ref ManifestRef, marker string) error

	GetMutationStatus(ctx context.Context, table DeletionTable, marker string) (*MutationStatus, error)

	KillMutation(ctx context.Context, table DeletionTable, marker string) error

	// OtherDeletionRunning reports an unfinished deletion mutation whose marker differs.
	OtherDeletionRunning(ctx context.Context, table DeletionTable, marker string) (bool, error)

	// CountSurvivors counts what a finished delete left behind. Rows ingested
	// after ingestedAfter are only counted in Reingested.
	CountSurvivors(ctx context.Context, scope *MeterUsageQueryParams, ref ManifestRef, ingestedAfter *time.Time) (*Survivors, error)
}

// DeletionTable names a table a deletion mutates.
type DeletionTable string

const (
	DeletionTableMeterUsage DeletionTable = "meter_usage"
	DeletionTableEvents     DeletionTable = "events"
)

// ManifestRef addresses one request's rows in deleted_events_logs.
type ManifestRef struct {
	TenantID      string
	EnvironmentID string
	RequestID     string
}

// DeletionCounts is what a deletion would remove.
type DeletionCounts struct {
	Events         uint64
	MeterUsageRows uint64
}

type MutationState string

const (
	MutationAbsent  MutationState = "ABSENT"
	MutationRunning MutationState = "RUNNING"
	MutationDone    MutationState = "DONE"
	MutationFailing MutationState = "FAILING"
)

type MutationStatus struct {
	State        MutationState
	FailingSince *time.Time
}

// Survivors is what verification found after the deletes.
type Survivors struct {
	ManifestMeterUsage uint64
	ManifestEvents     uint64
	ScopeMeterUsage    uint64
	ScopeEvents        uint64
	Reingested         uint64
}
