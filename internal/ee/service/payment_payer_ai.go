package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/agents/services/customermatch"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	// payerMatchCacheTTL is how long an answer for a payer name is reused, a "no match" included.
	payerMatchCacheTTL = 24 * time.Hour
	// payerMatchMinConfidence is the lowest AI confidence kept as a suggestion when the config sets none.
	payerMatchMinConfidence   = 60
	defaultPayerCallsPerHour  = 1000
	defaultPayerCostUSDPerDay = 5.0
	defaultPayerConcurrency   = 8
	defaultPayerRetries       = 2
	// payerRetryBackoff is the wait before the first retry; it doubles each time.
	payerRetryBackoff = 500 * time.Millisecond
)

// PaymentPayerMatcher asks the AI customer matcher (the contract matcher's agent, with a payment prompt) about a
// bank line: which customer the payer is and what the narration says. It only suggests: callers check the customer
// against the other signals and cap what it finds at a likely match. Answers are cached per environment and question,
// calls and spend are bounded per environment, and without a configured model it answers nothing, so classification
// works the same without it.
type PaymentPayerMatcher struct {
	matcher       customermatch.CustomerMatchServiceInterface
	enabled       bool
	minConfidence int
	callsPerHour  int
	costPerDay    float64
	// concurrency caps parallel calls for one run; retries is how often a failed call is tried again.
	concurrency int
	retries     int

	mu     sync.Mutex
	cache  map[string]payerMatchEntry
	budget map[string]*payerMatchBudget
}

type payerMatchEntry struct {
	match *types.AIMatchEvidence
	until time.Time
}

// payerMatchBudget is one environment's AI use: call times in the last hour and spend today.
type payerMatchBudget struct {
	calls   []time.Time
	day     string
	costUSD float64
}

func NewPaymentPayerMatcher(matcher customermatch.CustomerMatchServiceInterface, cfg *config.Configuration) *PaymentPayerMatcher {
	m := &PaymentPayerMatcher{
		matcher:       matcher,
		minConfidence: payerMatchMinConfidence,
		callsPerHour:  defaultPayerCallsPerHour,
		costPerDay:    defaultPayerCostUSDPerDay,
		concurrency:   defaultPayerConcurrency,
		retries:       defaultPayerRetries,
		cache:         map[string]payerMatchEntry{},
		budget:        map[string]*payerMatchBudget{},
	}
	if cfg == nil {
		return m
	}
	c := cfg.CustomerMatch
	m.enabled = c.Enabled
	if c.PossibleThreshold > 0 {
		m.minConfidence = max(c.PossibleThreshold, payerMatchMinConfidence)
	}
	if c.PaymentCallsPerHour > 0 {
		m.callsPerHour = c.PaymentCallsPerHour
	}
	if c.PaymentCostUSDPerDay > 0 {
		m.costPerDay = c.PaymentCostUSDPerDay
	}
	if c.PaymentAIConcurrency > 0 {
		m.concurrency = c.PaymentAIConcurrency
	}
	if c.PaymentAIRetries > 0 {
		m.retries = c.PaymentAIRetries
	}
	return m
}

// available reports a matcher that can be asked at all.
func (m *PaymentPayerMatcher) available() bool {
	return m != nil && m.enabled && m.matcher != nil && m.matcher.IsConfigured()
}

// paymentAssist is what the AI is asked about one bank line: who paid it and what its narration says.
type paymentAssist struct {
	payerName       string
	narration       string
	amount          string
	currency        string
	knownCustomerID string
}

// Assist asks the AI about one bank line: the payer's customer when knownCustomerID is empty, and what the narration
// says. A failed call is retried; the status says why there is no answer (not configured, over budget, failed or
// timed out), and an empty status means there was nothing to ask. A suggested customer is checked against the
// directory.
func (m *PaymentPayerMatcher) Assist(ctx context.Context, directory customermatch.CustomerDirectory, req paymentAssist) (*types.AIMatchEvidence, types.AIStatus) {
	if !m.available() {
		return nil, types.AIStatusNotConfigured
	}
	name := strings.Join(strings.Fields(strings.ToUpper(req.payerName)), " ")
	if name == "" && strings.TrimSpace(req.narration) == "" {
		return nil, ""
	}
	env := types.GetTenantID(ctx) + "|" + types.GetEnvironmentID(ctx)
	key := env + "|" + m.assistKey(name, req)
	if match, ok := m.cached(key); ok {
		return match, types.AIStatusOK
	}
	if !m.reserve(env) {
		return nil, types.AIStatusSkippedBudget
	}

	res, err := m.match(ctx, directory, req)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, types.AIStatusTimedOut
	}
	if err != nil {
		return nil, types.AIStatusFailed
	}
	if res.Usage != nil {
		m.spend(env, res.Usage.CostUSD)
	}

	evidence := &types.AIMatchEvidence{Model: res.Model, PromptVersion: customermatch.PaymentPromptVersion}
	if req.knownCustomerID == "" {
		m.withCustomer(ctx, directory, res, evidence)
	}
	if e := res.Extracted; e != nil {
		evidence.Extracted = &types.AIPaymentExtraction{PayerName: lo.FromPtr(e.PayerName), InvoiceReferences: e.InvoiceReferences}
		for _, line := range e.RemittanceLines {
			evidence.Extracted.RemittanceLines = append(evidence.Extracted.RemittanceLines, types.AIRemittanceLine{InvoiceNumber: line.InvoiceNumber, Amount: line.Amount})
		}
		if evidence.Extracted.PayerName == "" && len(evidence.Extracted.InvoiceReferences) == 0 && len(evidence.Extracted.RemittanceLines) == 0 {
			evidence.Extracted = nil
		}
	}
	if evidence.CustomerID == "" && evidence.Extracted == nil {
		evidence = nil
	}
	m.store(key, evidence)
	return evidence, types.AIStatusOK
}

// match calls the AI, retrying a failure with a doubling wait; a call the caller cancelled is not retried.
func (m *PaymentPayerMatcher) match(ctx context.Context, directory customermatch.CustomerDirectory, req paymentAssist) (*customermatch.MatchResult, error) {
	request := &customermatch.MatchRequest{
		LegalName:       req.payerName,
		Narration:       req.narration,
		Amount:          req.amount,
		Currency:        req.currency,
		KnownCustomerID: req.knownCustomerID,
		Subject:         customermatch.MatchSubjectPayment,
	}
	wait := payerRetryBackoff
	var err error
	for attempt := 0; attempt <= m.retries; attempt++ {
		var res *customermatch.MatchResult
		if res, err = m.matcher.Match(ctx, request, directory); err == nil {
			return res, nil
		}
		if ctx.Err() != nil || ierr.IsValidation(err) {
			return nil, err
		}
		if attempt < m.retries {
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(wait):
			}
			wait *= 2
		}
	}
	return nil, err
}

// withCustomer sets the best candidate the AI named, when confident enough and in the directory.
func (m *PaymentPayerMatcher) withCustomer(ctx context.Context, directory customermatch.CustomerDirectory, res *customermatch.MatchResult, evidence *types.AIMatchEvidence) {
	for _, c := range res.Candidates {
		if c.CustomerID != res.BestCustomerID || c.Confidence < m.minConfidence {
			continue
		}
		if _, err := directory.Get(ctx, c.CustomerID); err != nil {
			return
		}
		evidence.CustomerID, evidence.Confidence, evidence.Reason, evidence.MatchedOn = c.CustomerID, c.Confidence, c.Reason, c.Evidence
		return
	}
}

// assistKey identifies a question: the payer, narration, amount and known customer. Two lines from one payer
// differ in what their narration says, so the payer alone is never the key.
func (m *PaymentPayerMatcher) assistKey(name string, req paymentAssist) string {
	raw, _ := json.Marshal([]any{name, req.narration, req.amount, req.currency, req.knownCustomerID})
	sum := sha256.Sum256(raw)
	return "assist:" + hex.EncodeToString(sum[:])
}

func (m *PaymentPayerMatcher) cached(key string) (*types.AIMatchEvidence, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.cache[key]
	if !ok || clock.Now().After(entry.until) {
		return nil, false
	}
	return entry.match, true
}

func (m *PaymentPayerMatcher) store(key string, match *types.AIMatchEvidence) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cache[key] = payerMatchEntry{match: match, until: clock.Now().Add(payerMatchCacheTTL)}
}

// reserve takes one call from the environment's hourly allowance, unless that or today's spend is used up.
func (m *PaymentPayerMatcher) reserve(env string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := clock.Now()
	b := m.envBudget(env, now)
	recent := b.calls[:0]
	for _, at := range b.calls {
		if now.Sub(at) < time.Hour {
			recent = append(recent, at)
		}
	}
	b.calls = recent
	if len(b.calls) >= m.callsPerHour || b.costUSD >= m.costPerDay {
		return false
	}
	b.calls = append(b.calls, now)
	return true
}

func (m *PaymentPayerMatcher) spend(env string, costUSD float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.envBudget(env, clock.Now()).costUSD += costUSD
}

func (m *PaymentPayerMatcher) envBudget(env string, now time.Time) *payerMatchBudget {
	day := now.UTC().Format("2006-01-02")
	b, ok := m.budget[env]
	if !ok || b.day != day {
		calls := []time.Time{}
		if ok {
			calls = b.calls
		}
		b = &payerMatchBudget{calls: calls, day: day}
		m.budget[env] = b
	}
	return b
}

// parallelism is how many lines one run asks the AI about at once.
func (m *PaymentPayerMatcher) parallelism() int {
	if m == nil || m.concurrency < 1 {
		return 1
	}
	return m.concurrency
}
