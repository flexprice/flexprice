package testutil

import (
	"context"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// SeededUsage is one meter_usage row the store starts with.
type SeededUsage struct {
	EventID            string
	MeterID            string
	ExternalCustomerID string
	Timestamp          time.Time
	QtyTotal           decimal.Decimal
	Properties         string
	IngestedAt         time.Time
}

// SeededEvent is one events row the store starts with. Rows that also appear in
// SeededUsage are the metered set; rows that do not are the unmetered set.
type SeededEvent struct {
	EventID            string
	ExternalCustomerID string
	Timestamp          time.Time
	Properties         string
	IngestedAt         time.Time
}

// DeletedEventLog is one audit row the store wrote.
type DeletedEventLog struct {
	EventID            string
	MeterID            string
	ExternalCustomerID string
	QtyTotal           decimal.Decimal
	Properties         string
	DeletedAt          time.Time
	DeletedBy          string
	RequestID          string
}

// InMemoryDeletedEventsLogStore implements events.DeletedEventsLogRepository for
// tests. It holds the two source tables, applies the same scope the SQL applies,
// and records what it deleted so a test can assert the audit rows.
type InMemoryDeletedEventsLogStore struct {
	mu sync.Mutex

	usage  []SeededUsage
	stored []SeededEvent
	logs   []DeletedEventLog

	// RecordCalls counts RecordDeletedEvents calls, so a test can prove the audit
	// write happened before the deletes.
	RecordCalls int
	// MeterUsageMutations and EventMutations count the mutations issued, which is
	// how a test asserts exactly one per table per request.
	MeterUsageMutations int
	EventMutations      int

	// FailOn names a method that should return an error, for failure-path tests.
	// One of "resolve", "record", "delete_meter_usage", "delete_events",
	// "record_manifest", "submit_delete".
	FailOn string
	// OtherRunning is what OtherDeletionRunning reports.
	OtherRunning bool

	submitted []string
	killed    []string
	live      map[string]struct{}
	statuses  map[string][]events.MutationStatus
	// FailWith is the error FailOn returns. Defaults to a plain database error.
	FailWith error
}

func NewInMemoryDeletedEventsLogStore() *InMemoryDeletedEventsLogStore {
	return &InMemoryDeletedEventsLogStore{}
}

func (s *InMemoryDeletedEventsLogStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usage = nil
	s.stored = nil
	s.logs = nil
	s.RecordCalls = 0
	s.MeterUsageMutations = 0
	s.EventMutations = 0
	s.FailOn = ""
	s.FailWith = nil
	s.OtherRunning = false
	s.submitted = nil
	s.killed = nil
	s.live = nil
	s.statuses = nil
}

// SeedUsage adds meter_usage rows. Each one also implies an events row unless the
// test seeded a conflicting one already.
func (s *InMemoryDeletedEventsLogStore) SeedUsage(rows ...SeededUsage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usage = append(s.usage, rows...)
	for _, row := range rows {
		if lo.ContainsBy(s.stored, func(e SeededEvent) bool { return e.EventID == row.EventID }) {
			continue
		}
		s.stored = append(s.stored, SeededEvent{
			EventID:            row.EventID,
			ExternalCustomerID: row.ExternalCustomerID,
			Timestamp:          row.Timestamp,
			Properties:         row.Properties,
			IngestedAt:         row.IngestedAt,
		})
	}
}

// SeedEvents adds events rows with no meter_usage behind them.
func (s *InMemoryDeletedEventsLogStore) SeedEvents(rows ...SeededEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stored = append(s.stored, rows...)
}

// SeedLogs adds audit rows, such as an earlier request's leftovers.
func (s *InMemoryDeletedEventsLogStore) SeedLogs(rows ...DeletedEventLog) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, rows...)
}

// Logs returns the audit rows written so far.
func (s *InMemoryDeletedEventsLogStore) Logs() []DeletedEventLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]DeletedEventLog(nil), s.logs...)
}

// RemainingUsage returns the meter_usage rows that survived.
func (s *InMemoryDeletedEventsLogStore) RemainingUsage() []SeededUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SeededUsage(nil), s.usage...)
}

// RemainingEvents returns the events rows that survived.
func (s *InMemoryDeletedEventsLogStore) RemainingEvents() []SeededEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SeededEvent(nil), s.stored...)
}

func (s *InMemoryDeletedEventsLogStore) failure(method string) error {
	if s.FailOn != method {
		return nil
	}
	if s.FailWith != nil {
		return s.FailWith
	}
	return types.ErrMutationTimeout
}

// inScope applies the same predicate the SQL builds: customer, half-open period,
// the request's own event ids, and the meters when the scope names any.
func inScope(scope *events.MeterUsageQueryParams, customerID string, ts time.Time, eventID, meterID string) bool {
	if len(scope.ExternalCustomerIDs) > 0 && !lo.Contains(scope.ExternalCustomerIDs, customerID) {
		return false
	}
	if !scope.StartTime.IsZero() && ts.Before(scope.StartTime) {
		return false
	}
	if !scope.EndTime.IsZero() && !ts.Before(scope.EndTime) {
		return false
	}
	if len(scope.IDs) > 0 && !lo.Contains(scope.IDs, eventID) {
		return false
	}
	if meterID != "" && len(scope.MeterIDs) > 0 && !lo.Contains(scope.MeterIDs, meterID) {
		return false
	}
	return true
}

func (s *InMemoryDeletedEventsLogStore) ResolveEventIDs(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
) (*events.DeletionTargets, error) {
	if err := s.failure("resolve"); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	targets := &events.DeletionTargets{Metered: make([]string, 0), Unmetered: make([]string, 0)}
	for _, row := range s.usage {
		if !inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, row.MeterID) {
			continue
		}
		if !lo.Contains(targets.Metered, row.EventID) {
			targets.Metered = append(targets.Metered, row.EventID)
		}
		targets.MeterUsageRows++
	}

	// A meter-narrowed scope never matches an event with no meter usage.
	if len(scope.MeterIDs) > 0 {
		return targets, nil
	}

	for _, row := range s.stored {
		if !inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, "") {
			continue
		}
		if lo.Contains(targets.Metered, row.EventID) || lo.Contains(targets.Unmetered, row.EventID) {
			continue
		}
		targets.Unmetered = append(targets.Unmetered, row.EventID)
	}

	return targets, nil
}

func (s *InMemoryDeletedEventsLogStore) FindStrandedMeters(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	eventIDs []string,
) (*events.StrandedMeters, error) {
	if len(scope.MeterIDs) == 0 || len(eventIDs) == 0 {
		return &events.StrandedMeters{}, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stranded := &events.StrandedMeters{}
	seen := make(map[string]struct{})
	for _, row := range s.usage {
		if !lo.Contains(eventIDs, row.EventID) || lo.Contains(scope.MeterIDs, row.MeterID) {
			continue
		}
		if !inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, "") {
			continue
		}
		if _, ok := seen[row.EventID]; !ok {
			seen[row.EventID] = struct{}{}
			stranded.EventCount++
		}
		if !lo.Contains(stranded.MetersInvolved, row.MeterID) {
			stranded.MetersInvolved = append(stranded.MetersInvolved, row.MeterID)
		}
	}
	return stranded, nil
}

func (s *InMemoryDeletedEventsLogStore) RecordDeletedEvents(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	metered, unmetered []string,
	stamp events.DeletionStamp,
) error {
	if err := s.failure("record"); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.RecordCalls++

	properties := func(raw string) string {
		if stamp.SkipPayload {
			return ""
		}
		return raw
	}

	// One row per (event_id, meter_id).
	for _, row := range s.usage {
		if !lo.Contains(metered, row.EventID) {
			continue
		}
		if len(scope.MeterIDs) > 0 && !lo.Contains(scope.MeterIDs, row.MeterID) {
			continue
		}
		s.logs = append(s.logs, DeletedEventLog{
			EventID:            row.EventID,
			MeterID:            row.MeterID,
			ExternalCustomerID: row.ExternalCustomerID,
			QtyTotal:           row.QtyTotal,
			Properties:         properties(row.Properties),
			DeletedAt:          stamp.DeletedAt,
			DeletedBy:          stamp.DeletedBy,
			RequestID:          stamp.RequestID,
		})
	}

	// One row per unmetered event, meter_id '' and qty 0.
	for _, row := range s.stored {
		if !lo.Contains(unmetered, row.EventID) {
			continue
		}
		s.logs = append(s.logs, DeletedEventLog{
			EventID:            row.EventID,
			ExternalCustomerID: row.ExternalCustomerID,
			QtyTotal:           decimal.Zero,
			Properties:         properties(row.Properties),
			DeletedAt:          stamp.DeletedAt,
			DeletedBy:          stamp.DeletedBy,
			RequestID:          stamp.RequestID,
		})
	}

	return nil
}

func (s *InMemoryDeletedEventsLogStore) DeleteMeterUsage(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	eventIDs []string,
) error {
	if err := s.failure("delete_meter_usage"); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.MeterUsageMutations++

	s.usage = lo.Filter(s.usage, func(row SeededUsage, _ int) bool {
		if !lo.Contains(eventIDs, row.EventID) {
			return true
		}
		return !inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, row.MeterID)
	})
	return nil
}

func (s *InMemoryDeletedEventsLogStore) DeleteEvents(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	eventIDs []string,
) error {
	if err := s.failure("delete_events"); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.EventMutations++

	s.stored = lo.Filter(s.stored, func(row SeededEvent, _ int) bool {
		if !lo.Contains(eventIDs, row.EventID) {
			return true
		}
		return !inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, "")
	})
	return nil
}

func (s *InMemoryDeletedEventsLogStore) namedMeters(scope *events.MeterUsageQueryParams) []string {
	if len(scope.MeterIDs) > 0 {
		return scope.MeterIDs
	}
	if scope.MeterID != "" {
		return []string{scope.MeterID}
	}
	return nil
}

// narrowed returns a scope copy whose single meter id is folded into MeterIDs.
func (s *InMemoryDeletedEventsLogStore) narrowed(scope *events.MeterUsageQueryParams) *events.MeterUsageQueryParams {
	copied := *scope
	copied.MeterIDs = s.namedMeters(scope)
	return &copied
}

func (s *InMemoryDeletedEventsLogStore) usageInScope(scope *events.MeterUsageQueryParams) []SeededUsage {
	return lo.Filter(s.usage, func(row SeededUsage, _ int) bool {
		return inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, row.MeterID)
	})
}

func (s *InMemoryDeletedEventsLogStore) eventsInScope(scope *events.MeterUsageQueryParams) []SeededEvent {
	return lo.Filter(s.stored, func(row SeededEvent, _ int) bool {
		return inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, "")
	})
}

func (s *InMemoryDeletedEventsLogStore) hasUsage(eventID string) bool {
	return lo.ContainsBy(s.usage, func(row SeededUsage) bool { return row.EventID == eventID })
}

func (s *InMemoryDeletedEventsLogStore) manifestPairs(requestID string) map[[2]string]struct{} {
	pairs := make(map[[2]string]struct{})
	for _, row := range s.logs {
		if row.RequestID == requestID {
			pairs[[2]string{row.EventID, row.MeterID}] = struct{}{}
		}
	}
	return pairs
}

func (s *InMemoryDeletedEventsLogStore) manifestIDs(requestID string) map[string]struct{} {
	ids := make(map[string]struct{})
	for pair := range s.manifestPairs(requestID) {
		ids[pair[0]] = struct{}{}
	}
	return ids
}

// foldInEvents are events an earlier request recorded that still have no usage.
func (s *InMemoryDeletedEventsLogStore) foldInEvents(scope *events.MeterUsageQueryParams) []SeededEvent {
	meters := s.namedMeters(scope)
	return lo.Filter(s.eventsInScope(scope), func(row SeededEvent, _ int) bool {
		if s.hasUsage(row.EventID) {
			return false
		}
		return lo.ContainsBy(s.logs, func(log DeletedEventLog) bool {
			if log.EventID != row.EventID || log.ExternalCustomerID != row.ExternalCustomerID {
				return false
			}
			return len(meters) == 0 || lo.Contains(meters, log.MeterID)
		})
	})
}

func (s *InMemoryDeletedEventsLogStore) CountTargets(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
) (*events.DeletionCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	scope = s.narrowed(scope)
	ids := s.manifestIDs(ref.RequestID)

	usage := s.usageInScope(scope)
	for _, row := range usage {
		ids[row.EventID] = struct{}{}
	}
	if len(scope.MeterIDs) == 0 {
		for _, row := range s.eventsInScope(scope) {
			ids[row.EventID] = struct{}{}
		}
	}
	for _, row := range s.foldInEvents(scope) {
		ids[row.EventID] = struct{}{}
	}

	return &events.DeletionCounts{Events: uint64(len(ids)), MeterUsageRows: uint64(len(usage))}, nil
}

func (s *InMemoryDeletedEventsLogStore) CountStrandedMeters(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
) (*events.StrandedMeters, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	scope = s.narrowed(scope)
	if len(scope.MeterIDs) == 0 {
		return &events.StrandedMeters{}, nil
	}

	named := lo.Map(s.usageInScope(scope), func(row SeededUsage, _ int) string { return row.EventID })

	otherScope := *scope
	otherScope.MeterIDs = nil

	stranded := &events.StrandedMeters{}
	seen := make(map[string]struct{})
	for _, row := range s.usageInScope(&otherScope) {
		if lo.Contains(scope.MeterIDs, row.MeterID) || !lo.Contains(named, row.EventID) {
			continue
		}
		if _, ok := seen[row.EventID]; !ok {
			seen[row.EventID] = struct{}{}
			stranded.EventCount++
		}
		if !lo.Contains(stranded.MetersInvolved, row.MeterID) {
			stranded.MetersInvolved = append(stranded.MetersInvolved, row.MeterID)
		}
	}
	return stranded, nil
}

func (s *InMemoryDeletedEventsLogStore) RecordManifest(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	stamp events.DeletionStamp,
) (uint64, error) {
	if err := s.failure("record_manifest"); err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	scope = s.narrowed(scope)
	recorded := s.manifestPairs(stamp.RequestID)

	properties := func(raw string) string {
		if stamp.SkipPayload {
			return ""
		}
		return raw
	}

	var added uint64
	add := func(eventID, meterID, customerID, props string, qty decimal.Decimal) {
		pair := [2]string{eventID, meterID}
		if _, ok := recorded[pair]; ok {
			return
		}
		recorded[pair] = struct{}{}
		added++
		s.logs = append(s.logs, DeletedEventLog{
			EventID:            eventID,
			MeterID:            meterID,
			ExternalCustomerID: customerID,
			QtyTotal:           qty,
			Properties:         properties(props),
			DeletedAt:          stamp.DeletedAt,
			DeletedBy:          stamp.DeletedBy,
			RequestID:          stamp.RequestID,
		})
	}

	for _, row := range s.usageInScope(scope) {
		add(row.EventID, row.MeterID, row.ExternalCustomerID, row.Properties, row.QtyTotal)
	}

	if len(scope.MeterIDs) == 0 {
		for _, row := range s.eventsInScope(scope) {
			if !s.hasUsage(row.EventID) {
				add(row.EventID, "", row.ExternalCustomerID, row.Properties, decimal.Zero)
			}
		}
	}

	recordedIDs := s.manifestIDs(stamp.RequestID)
	for _, row := range s.foldInEvents(scope) {
		if _, ok := recordedIDs[row.EventID]; !ok {
			add(row.EventID, "", row.ExternalCustomerID, row.Properties, decimal.Zero)
		}
	}

	return added, nil
}

func (s *InMemoryDeletedEventsLogStore) CountManifest(ctx context.Context, ref events.ManifestRef) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return uint64(len(s.manifestPairs(ref.RequestID))), nil
}

func (s *InMemoryDeletedEventsLogStore) DeleteManifest(ctx context.Context, ref events.ManifestRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = lo.Filter(s.logs, func(row DeletedEventLog, _ int) bool { return row.RequestID != ref.RequestID })
	return nil
}

// Submitted returns every marker SubmitDelete received, in order.
func (s *InMemoryDeletedEventsLogStore) Submitted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.submitted...)
}

// Killed returns every marker KillMutation received, in order.
func (s *InMemoryDeletedEventsLogStore) Killed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.killed...)
}

// QueueMutationStatus makes GetMutationStatus return these for marker, in order,
// before falling back to DONE (submitted) or ABSENT.
func (s *InMemoryDeletedEventsLogStore) QueueMutationStatus(marker string, statuses ...events.MutationStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statuses == nil {
		s.statuses = make(map[string][]events.MutationStatus)
	}
	s.statuses[marker] = append(s.statuses[marker], statuses...)
}

func (s *InMemoryDeletedEventsLogStore) SubmitDelete(
	ctx context.Context,
	table events.DeletionTable,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
	marker string,
) error {
	if err := s.failure("submit_delete"); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	scope = s.narrowed(scope)
	manifest := s.manifestIDs(ref.RequestID)

	s.submitted = append(s.submitted, marker)
	if s.live == nil {
		s.live = make(map[string]struct{})
	}
	s.live[marker] = struct{}{}

	switch table {
	case events.DeletionTableMeterUsage:
		s.MeterUsageMutations++
		s.usage = lo.Filter(s.usage, func(row SeededUsage, _ int) bool {
			if _, ok := manifest[row.EventID]; !ok {
				return true
			}
			return !inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, row.MeterID)
		})
	case events.DeletionTableEvents:
		s.EventMutations++
		s.stored = lo.Filter(s.stored, func(row SeededEvent, _ int) bool {
			if _, ok := manifest[row.EventID]; !ok {
				return true
			}
			return !inScope(scope, row.ExternalCustomerID, row.Timestamp, row.EventID, "")
		})
	}
	return nil
}

func (s *InMemoryDeletedEventsLogStore) GetMutationStatus(
	ctx context.Context,
	table events.DeletionTable,
	marker string,
) (*events.MutationStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if queue := s.statuses[marker]; len(queue) > 0 {
		next := queue[0]
		s.statuses[marker] = queue[1:]
		return &next, nil
	}
	if _, ok := s.live[marker]; ok {
		return &events.MutationStatus{State: events.MutationDone}, nil
	}
	return &events.MutationStatus{State: events.MutationAbsent}, nil
}

func (s *InMemoryDeletedEventsLogStore) KillMutation(ctx context.Context, table events.DeletionTable, marker string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killed = append(s.killed, marker)
	delete(s.live, marker)
	delete(s.statuses, marker)
	return nil
}

func (s *InMemoryDeletedEventsLogStore) OtherDeletionRunning(ctx context.Context, table events.DeletionTable, marker string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.OtherRunning, nil
}

func (s *InMemoryDeletedEventsLogStore) CountSurvivors(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
	ingestedAfter *time.Time,
) (*events.Survivors, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	scope = s.narrowed(scope)
	manifest := s.manifestIDs(ref.RequestID)
	narrowed := len(scope.MeterIDs) > 0

	reingested := func(at time.Time) bool {
		return ingestedAfter != nil && at.After(*ingestedAfter)
	}

	survivors := &events.Survivors{}
	reingestedIDs := make(map[string]struct{})

	usagePairs := make(map[[2]string]struct{})
	for _, row := range s.usageInScope(scope) {
		if reingested(row.IngestedAt) {
			reingestedIDs[row.EventID] = struct{}{}
			continue
		}
		pair := [2]string{row.EventID, row.MeterID}
		if _, seen := usagePairs[pair]; seen {
			continue
		}
		usagePairs[pair] = struct{}{}
		if _, ok := manifest[row.EventID]; ok {
			survivors.ManifestMeterUsage++
		} else {
			survivors.ScopeMeterUsage++
		}
	}

	eventIDs := make(map[string]struct{})
	for _, row := range s.eventsInScope(scope) {
		_, inManifest := manifest[row.EventID]
		if reingested(row.IngestedAt) {
			if !narrowed || inManifest {
				reingestedIDs[row.EventID] = struct{}{}
			}
			continue
		}
		if _, seen := eventIDs[row.EventID]; seen {
			continue
		}
		eventIDs[row.EventID] = struct{}{}
		if inManifest {
			survivors.ManifestEvents++
		} else if !narrowed {
			survivors.ScopeEvents++
		}
	}

	survivors.Reingested = uint64(len(reingestedIDs))
	return survivors, nil
}
