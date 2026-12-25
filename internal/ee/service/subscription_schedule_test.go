package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
)

// TestSubscriptionSchedule_DomainHelpers tests the helper methods on SubscriptionSchedule
func TestSubscriptionSchedule_DomainHelpers(t *testing.T) {

	t.Run("CanBeCancelled returns false for executed schedule", func(t *testing.T) {
		schedule := &subscription.SubscriptionSchedule{
			Status:      types.ScheduleStatusExecuted,
			ScheduledAt: time.Now().Add(24 * time.Hour),
		}
		assert.False(t, schedule.CanBeCancelled())
	})

	t.Run("CanBeCancelled returns false for expired pending schedule", func(t *testing.T) {
		schedule := &subscription.SubscriptionSchedule{
			Status:      types.ScheduleStatusPending,
			ScheduledAt: time.Now().Add(-24 * time.Hour),
		}
		assert.False(t, schedule.CanBeCancelled())
	})

}
