package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingEventRepo struct {
	events.Repository
	inserted []*events.Event
}

func (r *recordingEventRepo) BulkInsertEvents(_ context.Context, evs []*events.Event) error {
	r.inserted = append(r.inserted, evs...)
	return nil
}

func (r *recordingEventRepo) InsertEventBatch(ctx context.Context, evs []*events.Event, _ string) error {
	return r.BulkInsertEvents(ctx, evs)
}

// TestEventConsumption_NoBillingCopy checks only the tenant's own event is stored, even where the billing tenant is local.
func TestEventConsumption_NoBillingCopy(t *testing.T) {
	cfg := &config.Configuration{Billing: config.BillingConfig{
		TenantID:      "t_billing",
		EnvironmentID: "env_billing",
	}}
	ev := events.NewEvent("api_call", "t1", "cust_1", map[string]interface{}{}, time.Now().UTC(), "evt_1", "", "api", "env_1")
	payload, err := json.Marshal(ev)
	require.NoError(t, err)

	tests := []struct {
		name string
		run  func(s *eventConsumptionService) error
	}{
		{"processMessage", func(s *eventConsumptionService) error {
			return s.processMessage(context.Background(), message.NewMessage("m1", payload))
		}},
		{"ProcessRawEvent", func(s *eventConsumptionService) error {
			return s.ProcessRawEvent(context.Background(), payload)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingEventRepo{}
			s := &eventConsumptionService{
				ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: cfg},
				eventRepo:     repo,
			}

			require.NoError(t, tt.run(s))
			require.Len(t, repo.inserted, 1, "only the tenant's own event is stored")
			assert.Equal(t, "t1", repo.inserted[0].TenantID)
		})
	}
}

type scopeRecordingWindow struct {
	tenants []string
}

func (w *scopeRecordingWindow) IsSuppressed(ctx context.Context, _ string, _ time.Time) bool {
	w.tenants = append(w.tenants, types.GetTenantID(ctx))
	return false
}

func scopedMsg(t *testing.T, batch events.EventBatch) *message.Message {
	t.Helper()
	payload, err := json.Marshal(batch)
	require.NoError(t, err)
	return message.NewMessage("m1", payload)
}

func mkEvt(id, tenant, env string) *events.Event {
	return events.NewEvent("api_call", tenant, "cust_1", map[string]interface{}{}, time.Now().UTC(), id, "", "api", env)
}

func TestEventConsumption_BulkScope(t *testing.T) {
	tests := []struct {
		name      string
		batch     events.EventBatch
		mdTenant  string
		wantIDs   []string
		wantTenat []string
	}{
		{"consistent", events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tA", "e1")}}, "", []string{"a"}, []string{"tA"}},
		{"empty falls back", events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "", "")}}, "", []string{"a"}, []string{"tA"}},
		{"other tenant dropped", events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tB", "e1"), mkEvt("b", "tA", "e1")}}, "", []string{"b"}, []string{"tA"}},
		{"other env dropped", events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tA", "e2")}}, "", nil, nil},
		{"metadata mismatch dropped", events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tA", "e1")}}, "tB", nil, nil},
		{"no scope anywhere dropped", events.EventBatch{Events: []*events.Event{mkEvt("a", "tB", "e1")}}, "", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingEventRepo{}
			win := &scopeRecordingWindow{}
			s := &eventConsumptionService{
				ServiceParams:  ServiceParams{Logger: logger.NewNoopLogger(), Config: &config.Configuration{}},
				eventRepo:      repo,
				deletionWindow: win,
			}
			ctx := context.WithValue(context.Background(), types.CtxTenantID, tt.mdTenant)

			require.NoError(t, s.processBulkMessage(ctx, scopedMsg(t, tt.batch)))

			var ids []string
			for _, e := range repo.inserted {
				ids = append(ids, e.ID)
			}
			assert.Equal(t, tt.wantIDs, ids)
			assert.Equal(t, tt.wantTenat, win.tenants)
		})
	}
}

func TestEventConsumption_SingleScope(t *testing.T) {
	tests := []struct {
		name     string
		mdTenant string
		mdEnv    string
		evt      *events.Event
		want     int
		wantErr  bool
	}{
		{"consistent", "tA", "e1", mkEvt("a", "tA", "e1"), 1, false},
		{"empty metadata uses payload", "", "", mkEvt("a", "tA", "e1"), 1, false},
		{"empty payload scope uses metadata", "tA", "e1", mkEvt("a", "", ""), 1, false},
		{"no environment anywhere", "tA", "", mkEvt("a", "tA", ""), 0, true},
		{"tenant mismatch", "tA", "e1", mkEvt("a", "tB", "e1"), 0, false},
		{"env mismatch", "tA", "e1", mkEvt("a", "tA", "e2"), 0, false},
	}
	for _, tt := range tests {
		for _, batched := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batched=%v", tt.name, batched), func(t *testing.T) {
				repo := &recordingEventRepo{}
				s := &eventConsumptionService{
					ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: &config.Configuration{}},
					eventRepo:     repo,
				}
				if batched {
					s.batcher = newEventBatcher(1, maxFlushMillis, 0, repo.InsertEventBatch, s.Logger)
					defer s.batcher.Close()
				}
				payload, err := json.Marshal(tt.evt)
				require.NoError(t, err)
				ctx := context.WithValue(context.Background(), types.CtxTenantID, tt.mdTenant)
				ctx = context.WithValue(ctx, types.CtxEnvironmentID, tt.mdEnv)

				err = s.processMessage(ctx, message.NewMessage("m1", payload))
				if tt.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				require.Len(t, repo.inserted, tt.want)
				if tt.want > 0 {
					assert.Equal(t, "tA", repo.inserted[0].TenantID)
					assert.Equal(t, "e1", repo.inserted[0].EnvironmentID)
				}
			})
		}
	}
}

type flakyEventRepo struct {
	events.Repository
	mu       sync.Mutex
	calls    int
	inserted map[string]bool
	fail     func(ctx context.Context, call int) error
}

func (r *flakyEventRepo) InsertEventBatch(ctx context.Context, evs []*events.Event, _ string) error {
	r.mu.Lock()
	r.calls++
	call := r.calls
	r.mu.Unlock()

	if r.fail != nil {
		if err := r.fail(ctx, call); err != nil {
			return err
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inserted == nil {
		r.inserted = make(map[string]bool)
	}
	for _, e := range evs {
		r.inserted[e.ID] = true
	}
	return nil
}

func (r *flakyEventRepo) has(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inserted[id]
}

// Invariant: ack implies inserted.
func TestBatchInsert_NoAckWithoutInsert(t *testing.T) {
	errCH := errors.New("clickhouse unavailable")
	blank := mkEvt("blank", "tA", "e1")
	blank.ExternalCustomerID = ""

	tests := []struct {
		name         string
		evts         []*events.Event
		flushSize    int
		writeTimeout time.Duration
		fail         func(ctx context.Context, call int) error
		closeFirst   bool
		cancelMid    bool
		wantAcked    int
	}{
		{"insert ok", []*events.Event{mkEvt("a", "tA", "e1")}, 0, 0, nil, false, false, 1},
		{"insert error nacks", []*events.Event{mkEvt("a", "tA", "e1")}, 0, 0,
			func(context.Context, int) error { return errCH }, false, false, 0},
		{"failed flush nacks every waiter", []*events.Event{mkEvt("a", "tA", "e1"), mkEvt("b", "tB", "e1")}, 2, 0,
			func(context.Context, int) error { return errCH }, false, false, 0},
		{"insert panic nacks", []*events.Event{mkEvt("a", "tA", "e1")}, 0, 0,
			func(context.Context, int) error { panic("driver bug") }, false, false, 0},
		{"stalled insert times out and nacks", []*events.Event{mkEvt("a", "tA", "e1")}, 0, 50 * time.Millisecond,
			func(ctx context.Context, _ int) error { <-ctx.Done(); return ctx.Err() }, false, false, 0},
		{"handler ctx cancelled mid-insert nacks", []*events.Event{mkEvt("a", "tA", "e1")}, 0, 0, nil, false, true, 0},
		{"enqueue after close nacks", []*events.Event{mkEvt("a", "tA", "e1")}, 0, 0, nil, true, false, 0},
		{"invalid event fails alone", []*events.Event{blank, mkEvt("a", "tA", "e1")}, 1, 0, nil, false, false, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &flakyEventRepo{fail: tt.fail}
			entered, release := make(chan struct{}), make(chan struct{})
			if tt.cancelMid {
				repo.fail = func(context.Context, int) error { close(entered); <-release; return nil }
			}
			s := &eventConsumptionService{
				ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: &config.Configuration{}},
				eventRepo:     repo,
			}
			flushSize := tt.flushSize
			if flushSize == 0 {
				flushSize = 1
			}
			s.batcher = newEventBatcher(flushSize, maxFlushMillis, tt.writeTimeout, repo.InsertEventBatch, s.Logger)
			if tt.closeFirst {
				s.batcher.Close()
			}
			defer s.batcher.Close()

			results := make([]error, len(tt.evts))
			var wg sync.WaitGroup
			for i, evt := range tt.evts {
				payload, err := json.Marshal(evt)
				require.NoError(t, err)

				ctx, cancel := context.WithCancel(scopedCtx(evt.TenantID, evt.EnvironmentID))
				if tt.cancelMid {
					go func() { <-entered; cancel() }()
				}
				defer cancel()

				wg.Add(1)
				go func(i int, msg *message.Message) {
					defer wg.Done()
					results[i] = s.processMessage(ctx, msg)
				}(i, message.NewMessage("m"+evt.ID, payload))
			}
			wg.Wait()
			if tt.cancelMid {
				close(release)
			}

			acked := 0
			for i, err := range results {
				if err != nil {
					continue
				}
				acked++
				assert.True(t, repo.has(tt.evts[i].ID), "event %s acked but not inserted", tt.evts[i].ID)
			}
			assert.Equal(t, tt.wantAcked, acked)
		})
	}
}

// Redelivery until ack; nothing may vanish.
func TestBatchInsert_RandomFailuresNeverLose(t *testing.T) {
	const total = 300
	var rngMu sync.Mutex
	rng := rand.New(rand.NewSource(42)) // #nosec G404 -- test fault injection
	repo := &flakyEventRepo{fail: func(context.Context, int) error {
		rngMu.Lock()
		roll := rng.Intn(100)
		rngMu.Unlock()

		switch {
		case roll < 5:
			panic("driver bug")
		case roll < 25:
			return errors.New("clickhouse unavailable")
		}
		return nil
	}}
	s := &eventConsumptionService{
		ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: &config.Configuration{}},
		eventRepo:     repo,
	}
	s.batcher = newEventBatcher(25, 5, 0, repo.InsertEventBatch, s.Logger)
	defer s.batcher.Close()

	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		tenant := fmt.Sprintf("t%d", i%4)
		evt := mkEvt(fmt.Sprintf("e%d", i), tenant, "env")
		payload, err := json.Marshal(evt)
		require.NoError(t, err)

		wg.Add(1)
		go func(id string, ctx context.Context, payload []byte) {
			defer wg.Done()
			for attempt := 0; attempt < 50; attempt++ {
				if err := s.processMessage(ctx, message.NewMessage(id, payload)); err != nil {
					continue
				}
				assert.True(t, repo.has(id), "event %s acked before insert", id)
				return
			}
			t.Errorf("event %s never acked", id)
		}(evt.ID, scopedCtx(tenant, "env"), payload)
	}
	wg.Wait()

	repo.mu.Lock()
	defer repo.mu.Unlock()
	assert.Len(t, repo.inserted, total)
}

func TestMeterUsageTracking_ScopeMismatchDropped(t *testing.T) {
	newSvc := func() *meterUsageTrackingService {
		return &meterUsageTrackingService{ServiceParams: ServiceParams{
			Logger: logger.NewNoopLogger(),
			Config: &config.Configuration{},
		}}
	}
	ctx := context.WithValue(context.Background(), types.CtxTenantID, "tA")
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, "e1")

	// nil MeterRepo panics if a mismatched event is processed.
	t.Run("bulk event tenant", func(t *testing.T) {
		b := events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tB", "e1")}}
		require.NoError(t, newSvc().processBulkMessage(ctx, scopedMsg(t, b)))
	})
	t.Run("bulk metadata vs envelope", func(t *testing.T) {
		b := events.EventBatch{TenantID: "tB", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tB", "e1")}}
		require.NoError(t, newSvc().processBulkMessage(ctx, scopedMsg(t, b)))
	})
	t.Run("single payload vs metadata", func(t *testing.T) {
		payload, err := json.Marshal(mkEvt("a", "tB", "e1"))
		require.NoError(t, err)
		require.NoError(t, newSvc().processMessage(ctx, message.NewMessage("m1", payload)))
	})
}

type lookupRecordingMeterRepo struct {
	meter.Repository
	scopes []string
}

func (r *lookupRecordingMeterRepo) GetMatchingMetersByEventName(ctx context.Context, _ string) ([]*meter.Meter, error) {
	r.scopes = append(r.scopes, types.GetTenantID(ctx)+"|"+types.GetEnvironmentID(ctx))
	return nil, nil
}

func scopedCtx(tenant, env string) context.Context {
	ctx := context.WithValue(context.Background(), types.CtxTenantID, tenant)
	return context.WithValue(ctx, types.CtxEnvironmentID, env)
}

func TestBulkScope_EffectiveScope(t *testing.T) {
	tests := []struct {
		name    string
		batch   events.EventBatch
		mdTen   string
		mdEnv   string
		wantIDs []string
		// Tenant and env seen by the meter lookup.
		wantScope string
	}{
		{"empty batch tenant, ctx A, event B", events.EventBatch{EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tB", "e1")}}, "tA", "e1", nil, ""},
		{"empty batch env, ctx e1, event e2", events.EventBatch{TenantID: "tA", Events: []*events.Event{mkEvt("a", "tA", "e2")}}, "tA", "e1", nil, ""},
		{"fully empty envelope, ctx A, event B", events.EventBatch{Events: []*events.Event{mkEvt("a", "tB", "e2")}}, "tA", "e1", nil, ""},
		{"empty batch tenant, ctx A, event A", events.EventBatch{EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tA", "e1")}}, "tA", "e1", []string{"a"}, "tA|e1"},
		{"empty batch, event empty falls back to ctx", events.EventBatch{Events: []*events.Event{mkEvt("a", "", "")}}, "tA", "e1", []string{"a"}, "tA|e1"},
		{"consistent", events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tA", "e1")}}, "tA", "e1", []string{"a"}, "tA|e1"},
		{"no scope anywhere, event scoped dropped", events.EventBatch{Events: []*events.Event{mkEvt("a", "tB", "e2")}}, "", "", nil, ""},
		{"no envelope, two tenants same id dropped", events.EventBatch{Events: []*events.Event{mkEvt("a", "tA", "e1"), mkEvt("a", "tB", "e1")}}, "", "", nil, ""},
		{"envelope env only, tenant from ctx", events.EventBatch{EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "", "")}}, "tA", "", []string{"a"}, "tA|e1"},
	}
	for _, tt := range tests {
		t.Run("events/"+tt.name, func(t *testing.T) {
			repo := &recordingEventRepo{}
			s := &eventConsumptionService{
				ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: &config.Configuration{}},
				eventRepo:     repo,
			}
			require.NoError(t, s.processBulkMessage(scopedCtx(tt.mdTen, tt.mdEnv), scopedMsg(t, tt.batch)))
			var ids []string
			for _, e := range repo.inserted {
				ids = append(ids, e.ID)
			}
			assert.Equal(t, tt.wantIDs, ids)
		})
		t.Run("meter/"+tt.name, func(t *testing.T) {
			mr := &lookupRecordingMeterRepo{}
			s := &meterUsageTrackingService{ServiceParams: ServiceParams{
				Logger:    logger.NewNoopLogger(),
				Config:    &config.Configuration{},
				MeterRepo: mr,
			}}
			require.NoError(t, s.processBulkMessage(scopedCtx(tt.mdTen, tt.mdEnv), scopedMsg(t, tt.batch)))
			if tt.wantIDs == nil {
				assert.Empty(t, mr.scopes)
				return
			}
			assert.Equal(t, []string{tt.wantScope}, mr.scopes)
		})
	}
}

func TestMeterUsageBulk_EmptyScopeSkipped(t *testing.T) {
	mr := &lookupRecordingMeterRepo{}
	s := &meterUsageTrackingService{ServiceParams: ServiceParams{
		Logger:    logger.NewNoopLogger(),
		Config:    &config.Configuration{},
		MeterRepo: mr,
	}}
	b := events.EventBatch{Events: []*events.Event{mkEvt("a", "", "")}}
	require.NoError(t, s.processBulkMessage(context.Background(), scopedMsg(t, b)))
	assert.Empty(t, mr.scopes)
}
