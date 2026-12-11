package banktransaction

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// paymentReclassifyDelay gathers a burst of invoice changes (a billing run finalizing many invoices) into one run.
const paymentReclassifyDelay = 2 * time.Second

// PaymentReclassifier refreshes match suggestions after invoices change, coalesced per environment: one run in
// flight at a time, scoped to the customers whose invoices changed, and one follow-up run for changes that arrived
// meanwhile. Delivery is best effort; POST /bank-transactions/classify recomputes everything.
type PaymentReclassifier struct {
	mu   sync.Mutex
	envs map[string]*reclassifyState
	// active counts drains under way; idle is closed when it falls back to zero.
	active int
	idle   chan struct{}
}

// reclassifyState is one environment's pending work: customers whose invoices changed, and bank lines whose payer
// the AI matcher should be asked about.
type reclassifyState struct {
	running   bool
	customers map[string]bool
	lines     map[string]bool
	ctx       context.Context
	matching  *paymentMatchingService
}

func NewPaymentReclassifier() *PaymentReclassifier {
	return &PaymentReclassifier{envs: map[string]*reclassifyState{}}
}

// Enqueue asks for the customer's pending bank lines to be classified again after the caller's transaction commits.
func (r *PaymentReclassifier) Enqueue(ctx context.Context, matching *paymentMatchingService, customerID string) {
	if r == nil || customerID == "" {
		return
	}
	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))
	start := func() { r.add(detached, matching, customerID) }
	if !types.RegisterPostCommit(ctx, start) {
		start()
	}
}

// EnqueueLines asks for these bank lines to be classified again with the AI payer matcher, after the caller's
// transaction commits.
func (r *PaymentReclassifier) EnqueueLines(ctx context.Context, matching *paymentMatchingService, lineIDs []string) {
	if r == nil || len(lineIDs) == 0 || !matching.matcher.available() {
		return
	}
	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))
	start := func() {
		r.queue(detached, matching, func(state *reclassifyState) {
			for _, id := range lineIDs {
				state.lines[id] = true
			}
		})
	}
	if !types.RegisterPostCommit(ctx, start) {
		start()
	}
}

func (r *PaymentReclassifier) add(ctx context.Context, matching *paymentMatchingService, customerID string) {
	r.queue(ctx, matching, func(state *reclassifyState) { state.customers[customerID] = true })
}

// queue records work for the environment and starts a drain unless one is running.
func (r *PaymentReclassifier) queue(ctx context.Context, matching *paymentMatchingService, record func(*reclassifyState)) {
	key := types.GetTenantID(ctx) + "|" + types.GetEnvironmentID(ctx)

	r.mu.Lock()
	defer r.mu.Unlock()
	state, ok := r.envs[key]
	if !ok {
		state = &reclassifyState{customers: map[string]bool{}, lines: map[string]bool{}}
		r.envs[key] = state
	}
	record(state)
	state.ctx, state.matching = ctx, matching
	if state.running {
		return
	}
	state.running = true
	r.begin()
	time.AfterFunc(paymentReclassifyDelay, func() { r.drain(key) })
}

// Wait blocks until every drain under way has finished, or ctx ends. Work queued meanwhile is waited
// for too. Use it before shutting down, and in tests before reading what a run wrote.
func (r *PaymentReclassifier) Wait(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.active == 0 {
		r.mu.Unlock()
		return nil
	}
	idle := r.idle
	r.mu.Unlock()
	select {
	case <-idle:
		return r.Wait(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// begin and end bracket a drain; call begin holding r.mu.
func (r *PaymentReclassifier) begin() {
	if r.active == 0 {
		r.idle = make(chan struct{})
	}
	r.active++
}

func (r *PaymentReclassifier) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active--
	if r.active == 0 {
		close(r.idle)
	}
}

// drain runs the environment's pending work until none is left.
func (r *PaymentReclassifier) drain(key string) {
	for {
		r.mu.Lock()
		state := r.envs[key]
		if len(state.customers) == 0 && len(state.lines) == 0 {
			delete(r.envs, key)
			r.mu.Unlock()
			r.end()
			return
		}
		customers, lines := lo.Keys(state.customers), lo.Keys(state.lines)
		state.customers, state.lines = map[string]bool{}, map[string]bool{}
		ctx, matching := state.ctx, state.matching
		r.mu.Unlock()

		if len(customers) > 0 {
			r.run(ctx, matching, classifyScope{customerIDs: customers, autoApply: true})
		}
		if len(lines) > 0 {
			r.run(ctx, matching, classifyScope{lineIDs: lines, useAI: true, autoApply: true})
		}
	}
}

func (r *PaymentReclassifier) run(ctx context.Context, matching *paymentMatchingService, scope classifyScope) {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			matching.Logger.Error(runCtx, "panic while reclassifying bank transactions", "error", fmt.Sprintf("%v", recovered))
		}
	}()

	if _, err := matching.classify(runCtx, scope); err != nil {
		matching.Logger.Error(runCtx, "failed to reclassify bank transactions", "error", err, "customers", len(scope.customerIDs), "lines", len(scope.lineIDs))
	}
}

// reclassifyListener matches a customer's pending bank lines again when the service layer reports its invoices changed.
type reclassifyListener struct {
	reclassifier *PaymentReclassifier
	matcher      *PaymentPayerMatcher
}

// NewBankTransactionReclassifier is the service layer's hook into the background reclassifier.
func NewBankTransactionReclassifier(reclassifier *PaymentReclassifier, matcher *PaymentPayerMatcher) service.BankTransactionReclassifier {
	return &reclassifyListener{reclassifier: reclassifier, matcher: matcher}
}

func (l *reclassifyListener) Reclassify(ctx context.Context, params service.ServiceParams, customerID string) {
	matching := NewPaymentMatchingService(params, l.reclassifier, l.matcher).(*paymentMatchingService)
	l.reclassifier.Enqueue(ctx, matching, customerID)
}
