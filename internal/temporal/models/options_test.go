package models

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

func TestCreateScheduleOptions_ToSDKOptions(t *testing.T) {
	opts := CreateScheduleOptions{
		ID:            "st_1",
		Spec:          client.ScheduleSpec{CronExpressions: []string{"30 9 * * *"}, TimeZoneName: "Asia/Kolkata"},
		Overlap:       enums.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL,
		Action:        &client.ScheduleWorkflowAction{TaskQueue: "export"},
		Paused:        true,
		CatchupWindow: 24 * time.Hour,
	}

	got := opts.ToSDKOptions()

	require.Equal(t, client.ScheduleOptions{
		ID:            "st_1",
		Spec:          opts.Spec,
		Overlap:       enums.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL,
		Action:        opts.Action,
		Paused:        true,
		CatchupWindow: 24 * time.Hour,
	}, got)
}
