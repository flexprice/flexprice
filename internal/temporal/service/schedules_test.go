package service

import (
	"context"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	subscriptionModels "github.com/flexprice/flexprice/internal/temporal/models/subscription"
	cronWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/cron"
	subscriptionWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	sdkclient "go.temporal.io/sdk/client"
)

// TestAllTemporalScheduleConfigsMatchServerScheduleIDs keeps schedule config ids aligned
// with types.AllTemporalServerScheduleIDs (used for schedule_id validation).
func TestAllTemporalScheduleConfigsMatchServerScheduleIDs(t *testing.T) {
	t.Parallel()
	configs := AllTemporalScheduleConfigs()
	ids := types.AllTemporalServerScheduleIDs()
	require.Equal(t, len(ids), len(configs), "each managed schedule must have a config entry")

	expected := make(map[types.ScheduleID]struct{}, len(ids))
	for _, id := range ids {
		expected[id] = struct{}{}
	}
	for _, cfg := range configs {
		_, ok := expected[cfg.ID]
		require.True(t, ok, "config id %q not in AllTemporalServerScheduleIDs", cfg.ID)
		delete(expected, cfg.ID)
		t.Run(cfg.ID.String(), func(t *testing.T) {
			require.Positive(t, cfg.Interval)
			require.GreaterOrEqual(t, cfg.Offset, time.Duration(0))
			require.Less(t, cfg.Offset, cfg.Interval)
			require.NoError(t, cfg.TaskQueue.Validate())
			workflowType := reflect.TypeOf(cfg.Workflow)
			require.NotNil(t, workflowType)
			require.Equal(t, reflect.Func, workflowType.Kind())
			require.Equal(t, 2, workflowType.NumIn(), "scheduled workflows take a context and one input")
			require.NotNil(t, cfg.Input)
			require.True(t, reflect.TypeOf(cfg.Input).AssignableTo(workflowType.In(1)), "input must match workflow signature")
		})
	}
	require.Empty(t, expected, "missing schedule config ids")
}

func TestAllTemporalScheduleConfigs_SubscriptionBilling(t *testing.T) {
	t.Parallel()
	config, found := lo.Find(AllTemporalScheduleConfigs(), func(cfg types.ScheduleConfig) bool {
		return cfg.ID == types.ScheduleIDSubscriptionBilling
	})
	require.True(t, found, "subscription billing must be set up at worker startup")
	require.Equal(t, 2*time.Minute, config.Interval)
	require.Equal(t, types.TemporalTaskQueueSubscription, config.TaskQueue)
	require.Equal(t, funcName(subscriptionWorkflows.ScheduleSubscriptionBillingWorkflow), funcName(config.Workflow))
	require.Equal(t, subscriptionModels.ScheduleSubscriptionBillingWorkflowInput{BatchSize: 100}, config.Input)
}

type scheduleSetupClient struct {
	client.TemporalClient
	handles map[string]*scheduleSetupHandle
	created []models.CreateScheduleOptions
}

func (c *scheduleSetupClient) GetScheduleHandle(_ context.Context, id string) models.ScheduleHandle {
	if c.handles[id] == nil {
		c.handles[id] = &scheduleSetupHandle{}
	}
	return c.handles[id]
}

func (c *scheduleSetupClient) CreateSchedule(_ context.Context, options models.CreateScheduleOptions) (models.ScheduleHandle, error) {
	c.created = append(c.created, options)
	handle := c.handles[options.ID]
	handle.schedule = &sdkclient.Schedule{
		Spec:   &options.Spec,
		Action: options.Action,
		Policy: &sdkclient.SchedulePolicies{Overlap: options.Overlap},
	}
	return handle, nil
}

type scheduleSetupHandle struct {
	models.ScheduleHandle
	schedule *sdkclient.Schedule
	updates  int
}

func (h *scheduleSetupHandle) Describe(context.Context) (*sdkclient.ScheduleDescription, error) {
	if h.schedule == nil {
		return nil, serviceerror.NewNotFound("missing schedule")
	}
	return &sdkclient.ScheduleDescription{Schedule: *h.schedule}, nil
}

func (h *scheduleSetupHandle) Update(_ context.Context, options sdkclient.ScheduleUpdateOptions) error {
	update, err := options.DoUpdate(sdkclient.ScheduleUpdateInput{
		Description: sdkclient.ScheduleDescription{Schedule: *h.schedule},
	})
	if err != nil {
		return err
	}
	h.schedule = update.Schedule
	h.updates++
	return nil
}

func TestEnsureSchedules(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "fresh install"
		if existing {
			name = "upgrade"
		}
		t.Run(name, func(t *testing.T) {
			configs := AllTemporalScheduleConfigs()
			tc := &scheduleSetupClient{handles: make(map[string]*scheduleSetupHandle)}
			if existing {
				for _, cfg := range configs {
					tc.handles[cfg.ID.String()] = &scheduleSetupHandle{schedule: &sdkclient.Schedule{
						Spec: &sdkclient.ScheduleSpec{},
						Action: &sdkclient.ScheduleWorkflowAction{
							Workflow: "OldWorkflow", TaskQueue: "old-queue",
						},
						State: &sdkclient.ScheduleState{Paused: true, Note: "operator paused"},
					}}
				}
			}

			ctx := context.Background()
			created := len(configs)
			if existing {
				created = 0
			}
			for attempt := 0; attempt < 2; attempt++ {
				require.NoError(t, EnsureSchedules(ctx, tc, logger.NewNoopLogger()))
				require.Len(t, tc.created, created, "restart must reuse existing schedules")
				require.Len(t, tc.handles, len(configs))
				for _, cfg := range configs {
					handle := tc.handles[cfg.ID.String()]
					require.NotNil(t, handle.schedule, "schedule %s must be ensured", cfg.ID)
					require.Equal(t, []sdkclient.ScheduleIntervalSpec{{Every: cfg.Interval, Offset: cfg.Offset}}, handle.schedule.Spec.Intervals)
					require.Equal(t, enumspb.SCHEDULE_OVERLAP_POLICY_SKIP, handle.schedule.Policy.Overlap)
					action, ok := handle.schedule.Action.(*sdkclient.ScheduleWorkflowAction)
					require.True(t, ok)
					require.Equal(t, funcName(cfg.Workflow), funcName(action.Workflow))
					require.Equal(t, cfg.TaskQueue.String(), action.TaskQueue)
					require.Equal(t, []interface{}{cfg.Input}, action.Args)
					if existing {
						require.Equal(t, attempt+1, handle.updates)
						require.Equal(t, &sdkclient.ScheduleState{Paused: true, Note: "operator paused"}, handle.schedule.State)
					} else {
						require.Equal(t, attempt, handle.updates)
					}
				}
			}
		})
	}
}

func TestAllTemporalScheduleConfigs_BillingInstalmentsDue(t *testing.T) {
	t.Parallel()
	config, found := lo.Find(AllTemporalScheduleConfigs(), func(cfg types.ScheduleConfig) bool {
		return cfg.ID == types.ScheduleIDBillingInstalmentsDue
	})
	require.True(t, found, "the instalment cron must be scheduled")
	require.Equal(t, 15*time.Minute, config.Interval)
	require.Equal(t, types.TemporalTaskQueueCron, config.TaskQueue)
	require.Equal(t, funcName(cronWorkflows.BillingInstalmentsDueWorkflow), funcName(config.Workflow))
	require.Equal(t, types.TemporalTaskQueueCron, types.TemporalBillingInstalmentsDueWorkflow.TaskQueue())
	require.NoError(t, types.ScheduleIDBillingInstalmentsDue.Validate())
	require.NoError(t, types.TemporalBillingInstalmentsDueWorkflow.Validate())
}

func funcName(fn any) string {
	return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
}

func TestAllTemporalScheduleConfigs_EventDeletion(t *testing.T) {
	t.Parallel()
	config, found := lo.Find(AllTemporalScheduleConfigs(), func(cfg types.ScheduleConfig) bool {
		return cfg.ID == types.ScheduleIDEventDeletion
	})
	require.True(t, found, "the event deletion run must be scheduled")
	require.Equal(t, 30*time.Minute, config.Interval)
	require.Equal(t, types.TemporalTaskQueueEventDeletion, config.TaskQueue)
	require.Equal(t, "EventDeletionSchedulerWorkflow", config.Workflow)
	require.Equal(t, types.TemporalTaskQueueEventDeletion, types.TemporalEventDeletionSchedulerWorkflow.TaskQueue())
	require.NoError(t, types.ScheduleIDEventDeletion.Validate())
}
