package events

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type DeletionRequest struct {
	ID            string `json:"id"`
	EnvironmentID string `json:"environment_id"`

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

func (r *DeletionRequest) IncludesTimestamp(ts time.Time) bool {
	if r == nil {
		return false
	}
	return !ts.Before(r.PeriodStart) && ts.Before(r.PeriodEnd)
}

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

type DeletionStamp struct {
	RequestID   string
	DeletedBy   string
	DeletedAt   time.Time
	SkipPayload bool
}

type StrandedMeters struct {
	EventCount     uint64
	MetersInvolved []string
}

type DeletionRequestRepository interface {
	CreateBulk(ctx context.Context, requests []*DeletionRequest) error

	ListAll(ctx context.Context, filter *types.EventDeletionRequestFilter) ([]*DeletionRequest, error)

	MarkTerminal(ctx context.Context, ids []string, status types.EventDeletionStatus, reason types.EventDeletionFailureReason) error

	ListByRequestID(ctx context.Context, requestID string) ([]*DeletionRequest, error)

	Claim(ctx context.Context, requestID string, notBefore time.Time) (bool, error)

	UpdateProgress(ctx context.Context, requestID string, progress *DeletionProgress) error
}

const MaxEventsPerRequest = 1_000_000

type DeletedEventsLogRepository interface {
	CountTargets(ctx context.Context, scope *MeterUsageQueryParams, ref ManifestRef) (*DeletionCounts, error)

	CountStrandedMeters(ctx context.Context, scope *MeterUsageQueryParams) (*StrandedMeters, error)

	RecordManifest(ctx context.Context, scope *MeterUsageQueryParams, stamp DeletionStamp) (uint64, error)

	CountManifest(ctx context.Context, ref ManifestRef) (uint64, error)

	ManifestIDsAfter(ctx context.Context, ref ManifestRef, after string, limit int) ([]string, error)

	DeleteManifest(ctx context.Context, ref ManifestRef) error

	SubmitDelete(ctx context.Context, table DeletionTable, scope *MeterUsageQueryParams, ref ManifestRef, marker string) error

	GetMutationStatus(ctx context.Context, table DeletionTable, marker string) (*MutationStatus, error)

	KillMutation(ctx context.Context, table DeletionTable, marker string) error

	OtherDeletionRunning(ctx context.Context, table DeletionTable, marker string) (bool, error)

	CountSurvivors(ctx context.Context, scope *MeterUsageQueryParams, ref ManifestRef, ingestedAfter *time.Time) (*Survivors, error)
}

type DeletionTable string

const (
	DeletionTableMeterUsage DeletionTable = "meter_usage"
	DeletionTableEvents     DeletionTable = "events"
)

type ManifestRef struct {
	TenantID      string
	EnvironmentID string
	RequestID     string
}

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
	State MutationState
}

type Survivors struct {
	ManifestMeterUsage uint64
	ManifestEvents     uint64
	ScopeMeterUsage    uint64
	ScopeEvents        uint64
	Reingested         uint64
}
