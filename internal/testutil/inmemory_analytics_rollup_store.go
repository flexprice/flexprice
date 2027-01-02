package testutil

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type InMemoryRollupConfigStore struct {
	mu      sync.Mutex
	configs map[[2]string]*usageanalytics.RollupConfig
}

func rollupScope(ctx context.Context) [2]string {
	return [2]string{types.GetTenantID(ctx), types.GetEnvironmentID(ctx)}
}

func cloneRollup(c *usageanalytics.RollupConfig) *usageanalytics.RollupConfig {
	if c == nil {
		return nil
	}
	out := *c
	out.PropertyMappings = slices.Clone(c.PropertyMappings)
	return &out
}

func (s *InMemoryRollupConfigStore) LookupForIngestion(ctx context.Context) (*usageanalytics.RollupConfig, error) {
	return s.Lookup(ctx)
}

func (s *InMemoryRollupConfigStore) Lookup(ctx context.Context) (*usageanalytics.RollupConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneRollup(s.configs[rollupScope(ctx)]), nil
}

func (s *InMemoryRollupConfigStore) Create(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configs == nil {
		s.configs = make(map[[2]string]*usageanalytics.RollupConfig)
	}
	key := rollupScope(ctx)
	if s.configs[key] != nil {
		return nil, ierr.ErrAlreadyExists
	}
	s.configs[key] = cloneRollup(c)
	return cloneRollup(c), nil
}

func (s *InMemoryRollupConfigStore) UpdateRollupState(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := rollupScope(ctx)
	old := s.configs[key]
	if old == nil || old.ID != c.ID || old.Version != c.Version {
		return nil, ierr.ErrVersionConflict
	}
	next := cloneRollup(old)
	next.Status = c.Status
	if c.Status == types.StatusArchived {
		next.LiveIngestionFrom = nil
	} else if c.LiveIngestionFrom != nil {
		next.LiveIngestionFrom = c.LiveIngestionFrom
	}
	next.BackfillComplete = false
	next.UpdatedAt, next.UpdatedBy = clock.Now(), types.GetUserID(ctx)
	next.Version++
	s.configs[key] = next
	return cloneRollup(next), nil
}

func (s *InMemoryRollupConfigStore) MarkBackfilled(ctx context.Context, id string, version int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.configs[rollupScope(ctx)]
	if c == nil || c.ID != id || c.Version != version || c.Status != types.StatusPublished {
		return ierr.ErrVersionConflict
	}
	c.BackfillComplete = true
	return nil
}

type InMemoryExpandedUsageStore struct {
	Batches [][]usageanalytics.ExpandedUsage
	Err     error
}

func (s *InMemoryExpandedUsageStore) BulkInsert(_ context.Context, rows []usageanalytics.ExpandedUsage) error {
	s.Batches = append(s.Batches, rows)
	return s.Err
}

// The ingestion test store has no ClickHouse rollup partitions.
func (*InMemoryExpandedUsageStore) ListDailyRollupPartitionsToRebuild(context.Context) ([]time.Time, error) {
	return nil, errors.ErrUnsupported
}

type InMemoryAnalyticsRollupDailyStore struct {
	PartitionDates []time.Time
	Err            error
}

func (s *InMemoryAnalyticsRollupDailyStore) RebuildDailyRollupPartition(_ context.Context, date time.Time) error {
	s.PartitionDates = append(s.PartitionDates, date)
	return s.Err
}
