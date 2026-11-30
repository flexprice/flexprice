package events

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	models "github.com/flexprice/flexprice/internal/temporal/models/events"
	"github.com/flexprice/flexprice/internal/types"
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
			activities := NewEventDeletionActivities(svc, logger.NewNoopLogger())

			err := activities.RecomputeDrafts(context.Background(), models.EventDeletionWorkflowInput{RequestID: "r1"})

			require.Error(t, err)
			var appErr *temporal.ApplicationError
			require.True(t, errors.As(err, &appErr))
			assert.Equal(t, !tt.wantRetryable, appErr.NonRetryable())
			assert.Len(t, svc.notedCodes, 1)
		})
	}
}
