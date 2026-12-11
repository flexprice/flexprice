package banktransaction

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/postgres"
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
	// imports are the statement files being classified, by environment and file hash.
	imports map[string]*importRun
	// active counts drains and import runs under way; idle is closed when it falls back to zero.
	active int
	idle   chan struct{}
}

// importRun is one statement file's classification in flight. A run on another server is known only by its lease:
// remote is set and startedAt and lines are unknown.
type importRun struct {
	fileSHA256 string
	startedAt  time.Time
	// lines is how many lines the run classifies; the file's other lines were done before it started.
	lines  int
	remote bool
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
	return &PaymentReclassifier{envs: map[string]*reclassifyState{}, imports: map[string]*importRun{}}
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

// Wait blocks until every drain and import run under way has finished, or ctx ends. Work queued meanwhile is waited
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

// begin and end bracket a drain or an import run; call begin holding r.mu.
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

// importRunTimeout bounds one file's classification, the AI reading every line included.
const importRunTimeout = 30 * time.Minute

// importLeasePrefix starts the session-lock key a file's classification holds while it runs.
const importLeasePrefix = "bank_import:"

// StartImport classifies a statement file's lines in the background, the AI reading each first, unless the file is
// already being classified on any server: a run holds the file's lease, a session advisory lock, for as long as it
// runs. It returns the run, or nil when another server's run holds the lease or the lease could not be taken.
// Progress is read from the stored rows (ImportProgress).
func (r *PaymentReclassifier) StartImport(ctx context.Context, matching *paymentMatchingService, fileSHA256 string, lineIDs []string) *importRun {
	key := r.importKey(ctx, fileSHA256)
	r.mu.Lock()
	if run, ok := r.imports[key]; ok {
		r.mu.Unlock()
		return run
	}
	run := &importRun{fileSHA256: fileSHA256, startedAt: clock.Now(), lines: len(lineIDs)}
	r.imports[key] = run
	r.begin()
	r.mu.Unlock()
	forget := func() {
		r.mu.Lock()
		delete(r.imports, key)
		r.mu.Unlock()
		r.end()
	}

	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))
	lease, ok, err := matching.DB.TryLockSession(detached, importLeasePrefix+key)
	if err != nil || !ok {
		forget()
		if err != nil {
			matching.Logger.Error(ctx, "failed to take a statement import's lease; not classifying it now", "error", err, "file_sha256", fileSHA256)
		}
		return nil
	}

	go func() {
		runCtx, cancel := context.WithTimeout(detached, importRunTimeout)
		defer cancel()
		defer forget()
		defer func() {
			if err := lease.Release(detached); err != nil {
				matching.Logger.Error(detached, "failed to release a statement import's lease", "error", err, "file_sha256", fileSHA256)
			}
		}()
		defer func() {
			if recovered := recover(); recovered != nil {
				matching.Logger.Error(runCtx, "panic classifying a statement import", "error", fmt.Sprintf("%v", recovered), "file_sha256", fileSHA256)
			}
		}()
		if _, err := matching.classify(runCtx, classifyScope{lineIDs: lineIDs, useAI: true, storeCustomerStage: true, autoApply: true}); err != nil {
			matching.Logger.Error(runCtx, "failed to classify a statement import", "error", err, "file_sha256", fileSHA256, "lines", len(lineIDs))
		}
	}()
	return run
}

// importRun is the file's classification in flight on this server, else a remote run when another server holds the
// file's lease, else nil.
func (r *PaymentReclassifier) importRun(ctx context.Context, db postgres.IClient, fileSHA256 string) (*importRun, error) {
	if r == nil {
		return nil, nil
	}
	key := r.importKey(ctx, fileSHA256)
	r.mu.Lock()
	run := r.imports[key]
	r.mu.Unlock()
	if run != nil {
		return run, nil
	}
	leased, err := db.IsSessionLocked(ctx, importLeasePrefix+key)
	if err != nil || !leased {
		return nil, err
	}
	return &importRun{fileSHA256: fileSHA256, remote: true}, nil
}

// processingFiles are the environment's statement files being classified now.
func (r *PaymentReclassifier) processingFiles(ctx context.Context) []string {
	if r == nil {
		return nil
	}
	prefix := r.importKey(ctx, "")
	r.mu.Lock()
	defer r.mu.Unlock()
	var files []string
	for key, run := range r.imports {
		if strings.HasPrefix(key, prefix) {
			files = append(files, run.fileSHA256)
		}
	}
	return files
}

func (r *PaymentReclassifier) importKey(ctx context.Context, fileSHA256 string) string {
	return types.GetTenantID(ctx) + "|" + types.GetEnvironmentID(ctx) + "|" + fileSHA256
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
