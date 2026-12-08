package events

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	models "github.com/flexprice/flexprice/internal/temporal/models/events"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
)

type recomputeFailingService struct {
	service.EventDeletionService
	recomputeErr error
	notedCodes   []string
}

func (f *recomputeFailingService) RecomputeDrafts(context.Context, string) error {
	return f.recomputeErr
}

func (f *recomputeFailingService) NoteFailure(_ context.Context, _ string, _ types.EventDeletionStep, code string) error {
	f.notedCodes = append(f.notedCodes, code)
	return nil
}

func TestRecomputeDrafts_FailureClassification(t *testing.T) {
	tests := []struct {
		name          string
		err           error
		wantRetryable bool
	}{
		{
			name:          "compute not found stays retryable",
			err:           fmt.Errorf("%w: %w", types.ErrEventDeletionRetryable, ierr.NewError("missing").Mark(ierr.ErrNotFound)),
			wantRetryable: true,
		},
		{
			name:          "compute validation stays retryable",
			err:           fmt.Errorf("%w: %w", types.ErrEventDeletionRetryable, ierr.NewError("bad").Mark(ierr.ErrValidation)),
			wantRetryable: true,
		},
		{
			name:          "edited draft refusal is permanent",
			err:           ierr.NewError("edited").Mark(ierr.ErrValidation),
			wantRetryable: false,
		},
		{
			name:          "plain failure is retryable",
			err:           errors.New("boom"),
			wantRetryable: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &recomputeFailingService{recomputeErr: tt.err}
			activities := NewEventDeletionActivities(svc, nil, nil, logger.NewNoopLogger())

			err := activities.EventDeletionRecomputeDrafts(context.Background(), models.EventDeletionWorkflowInput{RequestID: "r1"})

			require.Error(t, err)
			var appErr *temporal.ApplicationError
			require.True(t, errors.As(err, &appErr))
			assert.Equal(t, !tt.wantRetryable, appErr.NonRetryable())
			assert.Len(t, svc.notedCodes, 1)
		})
	}
}

type stubTenantService struct {
	service.TenantService
	tenantIDs []string
}

func (f *stubTenantService) GetAllTenants(context.Context) ([]*dto.TenantResponse, error) {
	return lo.Map(f.tenantIDs, func(id string, _ int) *dto.TenantResponse { return &dto.TenantResponse{ID: id} }), nil
}

type stubEnvironmentService struct {
	service.EnvironmentService
	environmentIDs map[string][]string
}

func (f *stubEnvironmentService) GetEnvironments(ctx context.Context, _ types.Filter) (*dto.ListEnvironmentsResponse, error) {
	ids := f.environmentIDs[types.GetTenantID(ctx)]

	return &dto.ListEnvironmentsResponse{
		Environments: lo.Map(ids, func(id string, _ int) dto.EnvironmentResponse { return dto.EnvironmentResponse{ID: id} }),
	}, nil
}

type pendingService struct {
	service.EventDeletionService
	byScope map[string]*service.PendingEventDeletions
	failFor string
}

func (f *pendingService) ListPending(ctx context.Context) (*service.PendingEventDeletions, error) {
	scope := types.GetTenantID(ctx) + "/" + types.GetEnvironmentID(ctx)
	if scope == f.failFor {
		return nil, errors.New("database down")
	}

	return f.byScope[scope], nil
}

func pendingRow(tenantID, environmentID, requestID, createdBy string, startedAgo time.Duration) *events.DeletionRequest {
	return &events.DeletionRequest{
		RequestID:     requestID,
		EnvironmentID: environmentID,
		StartedAt:     time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Add(-startedAgo),
		BaseModel:     types.BaseModel{TenantID: tenantID, CreatedBy: createdBy},
	}
}

func TestListPending_WalksTenantsAndEnvironmentsOldestFirst(t *testing.T) {
	completedAt := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	recheck := pendingRow("t1", "e1", "recheck_t1", "u1", 0)
	recheck.CompletedAt = &completedAt

	svc := &pendingService{
		failFor: "t2/e_broken",
		byScope: map[string]*service.PendingEventDeletions{
			"t1/e1": {
				Deletions: []*events.DeletionRequest{pendingRow("t1", "e1", "newer", "u1", time.Hour)},
				Rechecks:  []*events.DeletionRequest{recheck},
			},
			"t2/e2": {
				Deletions: []*events.DeletionRequest{pendingRow("t2", "e2", "older", "u2", 5*time.Hour)},
			},
			"t2/e_broken": {
				Deletions: []*events.DeletionRequest{pendingRow("t2", "e_broken", "never_listed", "u2", time.Minute)},
			},
		},
	}
	tenants := &stubTenantService{tenantIDs: []string{"t1", "t2"}}
	environments := &stubEnvironmentService{environmentIDs: map[string][]string{
		"t1": {"e1"},
		"t2": {"e_broken", "e2"},
	}}
	activities := NewEventDeletionActivities(svc, tenants, environments, logger.NewNoopLogger())

	pending, err := activities.EventDeletionListPending(context.Background())

	require.NoError(t, err)
	assert.Equal(t, []models.EventDeletionWorkflowInput{
		{TenantID: "t2", EnvironmentID: "e2", UserID: "u2", RequestID: "older"},
		{TenantID: "t1", EnvironmentID: "e1", UserID: "u1", RequestID: "newer"},
	}, pending.Deletions, "a failing environment is skipped, the rest are listed oldest first")
	assert.Equal(t, []models.EventDeletionWorkflowInput{
		{TenantID: "t1", EnvironmentID: "e1", UserID: "u1", RequestID: "recheck_t1"},
	}, pending.Rechecks)
}

func TestFail_AlreadyNotedFailureIsNotNotedAgain(t *testing.T) {
	svc := &recomputeFailingService{
		recomputeErr: ierr.WithError(types.ErrEventDeletionFailureNoted).Mark(ierr.ErrInvalidOperation),
	}
	activities := NewEventDeletionActivities(svc, nil, nil, logger.NewNoopLogger())

	err := activities.EventDeletionRecomputeDrafts(context.Background(), models.EventDeletionWorkflowInput{RequestID: "r1"})

	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	assert.True(t, appErr.NonRetryable())
	assert.Equal(t, ErrTypeFailureNoted, appErr.Type())
	assert.Empty(t, svc.notedCodes)
}

type pagedEnvironmentService struct {
	service.EnvironmentService
	total int
	calls int
}

func (f *pagedEnvironmentService) GetEnvironments(_ context.Context, filter types.Filter) (*dto.ListEnvironmentsResponse, error) {
	f.calls++

	end := min(filter.Offset+filter.Limit, f.total)
	page := make([]dto.EnvironmentResponse, 0, end-filter.Offset)
	for i := filter.Offset; i < end; i++ {
		page = append(page, dto.EnvironmentResponse{ID: fmt.Sprintf("e%d", i)})
	}

	return &dto.ListEnvironmentsResponse{Environments: page}, nil
}

type scopedPendingService struct {
	service.EventDeletionService
	deletions int
}

func (f *scopedPendingService) ListPending(ctx context.Context) (*service.PendingEventDeletions, error) {
	pending := &service.PendingEventDeletions{}
	if types.GetEnvironmentID(ctx) != "e1000" {
		return pending, nil
	}

	for i := 0; i < f.deletions; i++ {
		pending.Deletions = append(pending.Deletions,
			pendingRow("t1", "e1000", fmt.Sprintf("req_%04d", i), "u1", time.Duration(f.deletions-i)*time.Minute))
	}

	return pending, nil
}

func TestListPending_PagesThroughEveryEnvironmentAndCapsTheResult(t *testing.T) {
	environments := &pagedEnvironmentService{total: environmentPageSize + 1}
	svc := &scopedPendingService{deletions: service.MaxPendingDeletions + 20}
	activities := NewEventDeletionActivities(svc, &stubTenantService{tenantIDs: []string{"t1"}}, environments, logger.NewNoopLogger())

	pending, err := activities.EventDeletionListPending(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 2, environments.calls, "the 1001st environment sits on the second page")
	require.Len(t, pending.Deletions, service.MaxPendingDeletions, "the result is capped across tenants")
	assert.Equal(t, "req_0000", pending.Deletions[0].RequestID, "the oldest are kept")
}
