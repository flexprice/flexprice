package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/pubsub"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingEventRepo struct {
	events.Repository
	inserted []*events.Event
	err      error
}

func (r *recordingEventRepo) BulkInsertEvents(_ context.Context, evs []*events.Event) error {
	if r.err != nil {
		return r.err
	}
	r.inserted = append(r.inserted, evs...)
	return nil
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
	}{
		{"consistent", "tA", "e1", mkEvt("a", "tA", "e1"), 1},
		{"empty metadata uses payload", "", "", mkEvt("a", "tA", "e1"), 1},
		{"tenant mismatch", "tA", "e1", mkEvt("a", "tB", "e1"), 0},
		{"env mismatch", "tA", "e1", mkEvt("a", "tA", "e2"), 0},
	}
	for _, tt := range tests {
		payload, err := json.Marshal(tt.evt)
		require.NoError(t, err)
		ctx := context.WithValue(context.Background(), types.CtxTenantID, tt.mdTenant)
		ctx = context.WithValue(ctx, types.CtxEnvironmentID, tt.mdEnv)

		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingEventRepo{}
			s := &eventConsumptionService{
				ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: &config.Configuration{}},
				eventRepo:     repo,
			}

			require.NoError(t, s.processMessage(ctx, message.NewMessage("m1", payload)))
			assert.Len(t, repo.inserted, tt.want)
		})

		t.Run(tt.name+"/batch_to_bulk", func(t *testing.T) {
			repo := &recordingEventRepo{}
			bus := &recordingPubSub{}
			cfg := &config.Configuration{Kafka: config.KafkaConfig{TopicBulk: "events_bulk", BulkMaxBatchSize: 200}}
			s := &eventConsumptionService{
				ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: cfg},
				eventRepo:     repo,
				pubSub:        bus,
			}
			s.bulkBatcher = newEventBatcher(1, 60_000, 0, s.publishBatchLocal, s.Logger)
			defer s.bulkBatcher.Close()

			require.NoError(t, s.processMessageBatchToBulk(ctx, message.NewMessage("m1", payload)))
			require.Len(t, bus.published, tt.want)

			for _, pub := range bus.published {
				assert.Equal(t, "events_bulk", pub.topic)
				bulkCtx := context.WithValue(context.Background(), types.CtxTenantID, pub.msg.Metadata.Get("tenant_id"))
				bulkCtx = context.WithValue(bulkCtx, types.CtxEnvironmentID, pub.msg.Metadata.Get("environment_id"))
				require.NoError(t, s.processBulkMessage(bulkCtx, pub.msg))
			}
			require.Len(t, repo.inserted, tt.want)
			if tt.want > 0 {
				assert.Equal(t, tt.evt.ID, repo.inserted[0].ID)
				assert.Equal(t, "tA", repo.inserted[0].TenantID)
				assert.Equal(t, "e1", repo.inserted[0].EnvironmentID)
			}
		})
	}
}

type publishedMsg struct {
	topic string
	msg   *message.Message
}

type recordingPubSub struct {
	pubsub.PubSub
	mu        sync.Mutex
	calls     int
	published []publishedMsg
	// Optional failure injection per call.
	fail func(ctx context.Context, call int) error
}

func (r *recordingPubSub) Publish(ctx context.Context, topic string, msg *message.Message) error {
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
	r.published = append(r.published, publishedMsg{topic: topic, msg: msg})
	return nil
}

func (r *recordingPubSub) publishedIDs(t *testing.T) map[string]bool {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()

	ids := make(map[string]bool)
	for _, pub := range r.published {
		var batch events.EventBatch
		require.NoError(t, json.Unmarshal(pub.msg.Payload, &batch))
		for _, e := range batch.Events {
			ids[e.ID] = true
		}
	}
	return ids
}

// Invariant: ack implies published or inserted.
func TestBatchToBulk_NoAckWithoutPublish(t *testing.T) {
	errBroker := errors.New("broker unavailable")
	big := mkEvt("big", "tA", "e1")
	big.Properties["blob"] = strings.Repeat("x", 2048)

	tests := []struct {
		name           string
		evts           []*events.Event
		flushSize      int
		publishTimeout time.Duration
		fail           func(ctx context.Context, call int) error
		closeFirst     bool
		cancelAfter    time.Duration
		wantAcked      int
	}{
		{
			name:      "publish ok",
			evts:      []*events.Event{mkEvt("a", "tA", "e1")},
			wantAcked: 1,
		},
		{
			name:      "broker error nacks",
			evts:      []*events.Event{mkEvt("a", "tA", "e1")},
			fail:      func(context.Context, int) error { return errBroker },
			wantAcked: 0,
		},
		{
			name:      "partial batch publish nacks every waiter",
			evts:      []*events.Event{mkEvt("a", "tA", "e1"), mkEvt("b", "tB", "e1")},
			flushSize: 2,
			fail: func(_ context.Context, call int) error {
				if call == 2 {
					return errBroker
				}
				return nil
			},
			wantAcked: 0,
		},
		{
			name:      "publish panic nacks",
			evts:      []*events.Event{mkEvt("a", "tA", "e1")},
			fail:      func(context.Context, int) error { panic("producer bug") },
			wantAcked: 0,
		},
		{
			name:           "stalled publish times out and nacks",
			evts:           []*events.Event{mkEvt("a", "tA", "e1")},
			publishTimeout: 50 * time.Millisecond,
			fail: func(ctx context.Context, _ int) error {
				<-ctx.Done()
				return ctx.Err()
			},
			wantAcked: 0,
		},
		{
			name: "handler ctx cancelled mid-publish nacks",
			evts: []*events.Event{mkEvt("a", "tA", "e1")},
			fail: func(context.Context, int) error {
				time.Sleep(200 * time.Millisecond)
				return nil
			},
			cancelAfter: 20 * time.Millisecond,
			wantAcked:   0,
		},
		{
			name:       "enqueue after close nacks",
			evts:       []*events.Event{mkEvt("a", "tA", "e1")},
			closeFirst: true,
			wantAcked:  0,
		},
		{
			name:      "oversized broker reject nacks",
			evts:      []*events.Event{big},
			fail:      func(context.Context, int) error { return errBroker },
			wantAcked: 0,
		},
		{
			name:      "oversized acks after publish",
			evts:      []*events.Event{big},
			wantAcked: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingEventRepo{}
			bus := &recordingPubSub{fail: tt.fail}
			cfg := &config.Configuration{Kafka: config.KafkaConfig{TopicBulk: "events_bulk", BulkMaxBatchSize: 200, BulkMaxBatchBytes: 1024}}
			s := &eventConsumptionService{
				ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: cfg},
				eventRepo:     repo,
				pubSub:        bus,
			}
			flushSize := tt.flushSize
			if flushSize == 0 {
				flushSize = 1
			}
			s.bulkBatcher = newEventBatcher(flushSize, 60_000, tt.publishTimeout, s.publishBatchLocal, s.Logger)
			if tt.closeFirst {
				s.bulkBatcher.Close()
			}
			defer s.bulkBatcher.Close()

			results := make([]error, len(tt.evts))
			var wg sync.WaitGroup
			for i, evt := range tt.evts {
				payload, err := json.Marshal(evt)
				require.NoError(t, err)

				ctx, cancel := context.WithCancel(scopedCtx(evt.TenantID, evt.EnvironmentID))
				if tt.cancelAfter > 0 {
					time.AfterFunc(tt.cancelAfter, cancel)
				}
				defer cancel()

				wg.Add(1)
				go func(i int, msg *message.Message) {
					defer wg.Done()
					results[i] = s.processMessageBatchToBulk(ctx, msg)
				}(i, message.NewMessage("m"+evt.ID, payload))
			}
			wg.Wait()

			published := bus.publishedIDs(t)
			acked := 0
			for i, err := range results {
				if err != nil {
					continue
				}
				acked++
				id := tt.evts[i].ID
				stored := false
				for _, e := range repo.inserted {
					stored = stored || e.ID == id
				}
				assert.True(t, published[id] || stored, "event %s acked but neither published nor inserted", id)
			}
			assert.Equal(t, tt.wantAcked, acked)
		})
	}
}

// Redelivery until ack; nothing may vanish.
func TestBatchToBulk_RandomFailuresNeverLose(t *testing.T) {
	const total = 300
	var rngMu sync.Mutex
	rng := rand.New(rand.NewSource(42)) // #nosec G404 -- test fault injection
	bus := &recordingPubSub{fail: func(context.Context, int) error {
		rngMu.Lock()
		roll := rng.Intn(100)
		rngMu.Unlock()

		switch {
		case roll < 5:
			panic("producer bug")
		case roll < 25:
			return errors.New("broker unavailable")
		}
		return nil
	}}
	cfg := &config.Configuration{Kafka: config.KafkaConfig{TopicBulk: "events_bulk", BulkMaxBatchSize: 7}}
	s := &eventConsumptionService{
		ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: cfg},
		pubSub:        bus,
	}
	s.bulkBatcher = newEventBatcher(25, 5, 0, s.publishBatchLocal, s.Logger)
	defer s.bulkBatcher.Close()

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
				if err := s.processMessageBatchToBulk(ctx, message.NewMessage(id, payload)); err != nil {
					continue
				}
				assert.True(t, bus.publishedIDs(t)[id], "event %s acked before publish", id)
				return
			}
			t.Errorf("event %s never acked", id)
		}(evt.ID, scopedCtx(tenant, "env"), payload)
	}
	wg.Wait()

	assert.Len(t, bus.publishedIDs(t), total)
}

func TestValidateBatchToBulk(t *testing.T) {
	valid := func() *config.Configuration {
		return &config.Configuration{
			Kafka:                config.KafkaConfig{TopicBulk: "events_bulk"},
			EventProcessing:      config.EventProcessingConfig{Topic: "events"},
			BulkEventConsumption: config.BulkEventConsumptionConfig{Enabled: true, Topic: "events_bulk"},
			BulkMeterUsageTracking: config.BulkMeterUsageTrackingConfig{
				Enabled:                      true,
				Topic:                        "events_bulk",
				PostInsertSideEffectsEnabled: true,
			},
		}
	}
	tests := []struct {
		name    string
		mutate  func(c *config.Configuration)
		wantErr string
	}{
		{"valid", func(c *config.Configuration) {}, ""},
		{"empty topic_bulk", func(c *config.Configuration) { c.Kafka.TopicBulk = "" }, "kafka.topic_bulk must be set"},
		{"bulk consumer off", func(c *config.Configuration) { c.BulkEventConsumption.Enabled = false }, "bulk_event_consumption.enabled"},
		{"bulk consumer other topic", func(c *config.Configuration) { c.BulkEventConsumption.Topic = "raw_events" }, "must equal kafka.topic_bulk"},
		{"bulk topic is source topic", func(c *config.Configuration) {
			c.Kafka.TopicBulk = "events"
			c.BulkEventConsumption.Topic = "events"
			c.BulkMeterUsageTracking.Topic = "events"
		}, "must differ from event_processing.topic"},
		{"bulk meter off", func(c *config.Configuration) { c.BulkMeterUsageTracking.Enabled = false }, "bulk_meter_usage_tracking.enabled"},
		{"bulk meter other topic", func(c *config.Configuration) { c.BulkMeterUsageTracking.Topic = "raw_events" }, "bulk_meter_usage_tracking.topic"},
		{"bulk meter side effects off", func(c *config.Configuration) { c.BulkMeterUsageTracking.PostInsertSideEffectsEnabled = false }, "post_insert_side_effects_enabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid()
			tt.mutate(cfg)

			err := validateBatchToBulk(cfg)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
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
	tests := []struct {
		name       string
		batch      events.EventBatch
		wantLookup []string
	}{
		{"empty scope skipped", events.EventBatch{Events: []*events.Event{mkEvt("a", "", "")}}, nil},
		{"scoped batch metered", events.EventBatch{TenantID: "tA", EnvironmentID: "e1", Events: []*events.Event{mkEvt("a", "tA", "e1")}}, []string{"tA|e1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mr := &lookupRecordingMeterRepo{}
			s := &meterUsageTrackingService{ServiceParams: ServiceParams{
				Logger:    logger.NewNoopLogger(),
				Config:    &config.Configuration{},
				MeterRepo: mr,
			}}
			require.NoError(t, s.processBulkMessage(context.Background(), scopedMsg(t, tt.batch)))
			assert.Equal(t, tt.wantLookup, mr.scopes)
		})
	}
}

func TestBatchToBulk_Routing(t *testing.T) {
	big := mkEvt("big", "tA", "e1")
	big.Properties["blob"] = strings.Repeat("x", 2048)
	blank := mkEvt("blank", "tA", "e1")
	blank.EventName = ""

	tests := []struct {
		name          string
		evt           *events.Event
		wantErr       bool
		wantPublished int
		wantDirect    int
	}{
		{"small event batched", mkEvt("a", "tA", "e1"), false, 1, 0},
		{"oversized event published alone", big, false, 1, 0},
		{"invalid event fails alone", blank, true, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingEventRepo{}
			bus := &recordingPubSub{}
			cfg := &config.Configuration{Kafka: config.KafkaConfig{TopicBulk: "events_bulk", BulkMaxBatchSize: 200, BulkMaxBatchBytes: 1024}}
			s := &eventConsumptionService{
				ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: cfg},
				eventRepo:     repo,
				pubSub:        bus,
			}
			s.bulkBatcher = newEventBatcher(1, 60_000, 0, s.publishBatchLocal, s.Logger)
			defer s.bulkBatcher.Close()
			payload, err := json.Marshal(tt.evt)
			require.NoError(t, err)

			err = s.processMessageBatchToBulk(scopedCtx("tA", "e1"), message.NewMessage("m1", payload))

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Len(t, bus.published, tt.wantPublished)
			assert.Len(t, repo.inserted, tt.wantDirect)
		})
	}
}

func TestMeterUsageTracking_BatchToBulkSkipsEventsTopic(t *testing.T) {
	cfg := &config.Configuration{
		MeterUsageTracking: config.MeterUsageTrackingConfig{Enabled: true, Topic: "events"},
		EventProcessing:    config.EventProcessingConfig{Enabled: true, BatchToBulk: true},
	}
	s := &meterUsageTrackingService{ServiceParams: ServiceParams{Logger: logger.NewNoopLogger(), Config: cfg}}

	// nil router panics if a handler registers.
	assert.NotPanics(t, func() { s.RegisterHandler(nil, cfg) })
}
