package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPlanChangeTiming_ChangeRequest(t *testing.T) {
	tests := []struct {
		timing        PlanChangeTiming
		wantChangeAt  ScheduleType
		wantProration ProrationBehavior
	}{
		{PlanChangeTimingNowProrated, ScheduleTypeImmediate, ProrationBehaviorCreateProrations},
		{PlanChangeTimingNow, ScheduleTypeImmediate, ProrationBehaviorNone},
		{PlanChangeTimingNowWithCredit, ScheduleTypeImmediate, ProrationBehaviorCreateProrations},
		{PlanChangeTimingAtRenewal, ScheduleTypePeriodEnd, ProrationBehaviorNone},
	}
	for _, tt := range tests {
		t.Run(string(tt.timing), func(t *testing.T) {
			assert.Equal(t, tt.wantChangeAt, tt.timing.ChangeAt())
			assert.Equal(t, tt.wantProration, tt.timing.ProrationBehavior())
		})
	}
}
