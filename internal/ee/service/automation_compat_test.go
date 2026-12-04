package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/stretchr/testify/require"
)

func TestLegacyPlaybookRunnerIsRetired(t *testing.T) {
	s := NewPlaybookService(ServiceParams{})
	require.ErrorContains(t, s.RunPlaybooks(context.Background()), "retired")
	_, err := s.RunEnvironment(context.Background())
	require.ErrorContains(t, err, "retired")
}

func TestAutomationReminderWeekendGuard(t *testing.T) {
	ctx := reminderCtxFor("guard-tenant", "guard-env")
	f := newPlaybookFixture(t, ctx)
	p := f.params(f.reminders)
	p.PlaybookRunRepo = f.store
	s := &playbookService{ServiceParams: p}
	for _, tc := range []struct {
		day      int
		allowed  bool
		retryDay int
	}{{4, true, 4}, {5, false, 7}, {6, false, 7}, {7, true, 7}} {
		now := time.Date(2026, time.December, tc.day, 12, 0, 0, 0, time.UTC)
		next, allowed, err := s.emailGuardrail(ctx, &collections.Playbook{SkipWeekends: true}, &collections.PlaybookRun{CustomerID: "customer"}, now)
		require.NoError(t, err)
		require.Equal(t, tc.allowed, allowed)
		require.Equal(t, tc.retryDay, next.Day())
	}
}
