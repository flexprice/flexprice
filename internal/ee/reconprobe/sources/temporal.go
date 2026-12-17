package sources

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
)

const maxTemporalPages = 100

// TemporalSource executes read-only Visibility queries against Temporal.
type TemporalSource struct {
	client    client.Client
	namespace string
	pageSize  int
}

// OpenTemporal constructs a lazy read-only Temporal client.
func OpenTemporal(cfg config.TemporalSourceConfig, lg *slog.Logger) (*TemporalSource, error) {
	addr := strings.TrimSpace(cfg.Address)
	if !cfg.Enabled || addr == "" {
		return nil, ErrTemporalNotConfigured
	}
	ns := strings.TrimSpace(cfg.Namespace)
	if ns == "" {
		ns = client.DefaultNamespace
	}
	pageSize := cfg.PageSize
	if pageSize < 1 {
		pageSize = 1000
	}
	if pageSize > math.MaxInt32 {
		return nil, fmt.Errorf("sources/temporal: page_size %d exceeds maximum %d", pageSize, math.MaxInt32)
	}
	if lg == nil {
		lg = slog.Default()
	}

	c, err := client.NewLazyClient(client.Options{
		HostPort:  addr,
		Namespace: ns,
		Logger:    tlog.NewStructuredLogger(lg),
	})
	if err != nil {
		return nil, fmt.Errorf("sources/temporal: create client: %w", err)
	}

	return &TemporalSource{
		client:    c,
		namespace: ns,
		pageSize:  pageSize,
	}, nil
}

// Ping verifies Temporal frontend health.
func (t *TemporalSource) Ping(ctx context.Context) error {
	if t == nil || t.client == nil {
		return nil
	}
	if _, err := t.client.CheckHealth(ctx, &client.CheckHealthRequest{}); err != nil {
		return fmt.Errorf("sources/temporal: health check: %w", err)
	}
	return nil
}

// Close closes the underlying Temporal client.
func (t *TemporalSource) Close() error {
	if t == nil || t.client == nil {
		return nil
	}
	t.client.Close()
	return nil
}

// ListUsageAlertWorkflows executes a single paginated bulk Visibility query for
// UsageAlertWorkflow executions started at or after startAfter, keyed by WorkflowID.
func (t *TemporalSource) ListUsageAlertWorkflows(ctx context.Context, startAfter time.Time) (map[string][]WorkflowExecution, error) {
	if t == nil || t.client == nil {
		return nil, ErrTemporalNotConfigured
	}

	query := fmt.Sprintf("WorkflowType = 'UsageAlertWorkflow' AND StartTime >= '%s'", startAfter.UTC().Format(time.RFC3339))
	out := make(map[string][]WorkflowExecution)

	var nextToken []byte
	for page := 0; page < maxTemporalPages; page++ {
		resp, err := t.client.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{
			Namespace:     t.namespace,
			PageSize:      int32(t.pageSize),
			Query:         query,
			NextPageToken: nextToken,
		})
		if err != nil {
			return nil, fmt.Errorf("sources/temporal: list usage alert workflows: %w", err)
		}

		for _, info := range resp.GetExecutions() {
			if info == nil || info.GetExecution() == nil {
				continue
			}
			exec := WorkflowExecution{
				WorkflowID: info.GetExecution().GetWorkflowId(),
				RunID:      info.GetExecution().GetRunId(),
				Status:     mapWorkflowStatus(info.GetStatus()),
			}
			if st := info.GetStartTime(); st != nil {
				exec.StartTime = st.AsTime().UTC()
			}
			if ct := info.GetCloseTime(); ct != nil {
				closeTime := ct.AsTime().UTC()
				exec.CloseTime = &closeTime
			}
			out[exec.WorkflowID] = append(out[exec.WorkflowID], exec)
		}

		nextToken = resp.GetNextPageToken()
		if len(nextToken) == 0 {
			break
		}
	}
	if len(nextToken) > 0 {
		return nil, fmt.Errorf("sources/temporal: list usage alert workflows truncated after %d pages (page_size=%d); increase sources.temporal.page_size or narrow window", maxTemporalPages, t.pageSize)
	}

	return out, nil
}

func mapWorkflowStatus(s enumspb.WorkflowExecutionStatus) WorkflowStatus {
	switch s {
	case enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING:
		return WorkflowStatusRunning
	case enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED:
		return WorkflowStatusCompleted
	case enumspb.WORKFLOW_EXECUTION_STATUS_FAILED:
		return WorkflowStatusFailed
	case enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED:
		return WorkflowStatusCanceled
	case enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED:
		return WorkflowStatusTerminated
	case enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW:
		return WorkflowStatusContinuedAsNew
	case enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT:
		return WorkflowStatusTimedOut
	default:
		return WorkflowStatusUnknown
	}
}
