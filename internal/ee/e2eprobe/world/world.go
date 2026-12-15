// Package world provisions and binds the probe's fixtures: shared catalog
// entities, long-lived personas and the ephemeral customers scenarios clone.
package world

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/logger"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
	"github.com/flexprice/go-sdk/v2/models/types"
)

const (
	EphemeralPrefix    = "e2eprobe-eph-"
	PersistentCohort   = "persistent"
	EphemeralCohort    = "ephemeral"
	MultiCadenceCohort = "multi_cadence_quarterly"
)

// World holds the live state behind a suite.
type World struct {
	client       e2eprobe.Client
	suite        *suite.Suite
	runID        string
	lg           *logger.Logger
	mu           sync.RWMutex
	fixtures     *Fixtures
	personas     map[string]*Persona
	eph          *Ephemerals
	sweepers     map[string]OrphanSweeper
	sweeperOrder []string
	now          func() time.Time
	// tenantID and environmentID are read off the first customer response, so
	// alerts can name them without an extra call or configuration.
	tenantID      string
	environmentID string
	// settingGaps says, per setting key, why the probe could not make the
	// suite's value hold; preflight reports it with the fix.
	settingGaps map[string]string
	// settingWrittenAt is when the probe last wrote a setting the API then
	// held, so a read that still lags is not mistaken for a need.
	settingWrittenAt map[string]time.Time
}

func New(c e2eprobe.Client, s *suite.Suite, runID string, lg *logger.Logger) *World {
	w := &World{client: c, suite: s, runID: runID, lg: lg, fixtures: newFixtures(), personas: map[string]*Persona{}, eph: NewEphemerals(), now: time.Now, settingGaps: map[string]string{}, settingWrittenAt: map[string]time.Time{}}
	for _, spec := range s.Personas {
		w.personas[spec.Name] = newPersona(spec)
	}
	return w
}

// Provision makes the live tenant match the suite: shared fixtures first, then
// every persona. A persona that fails keeps its last good state and is reported
// in the joined error; the others still provision.
func (w *World) Provision(ctx context.Context) error {
	if err := w.provisionFixtures(ctx); err != nil {
		return fmt.Errorf("fixtures: %w", err)
	}
	var errs []error
	for _, spec := range w.suite.Personas {
		p := w.personas[spec.Name]
		scratch := p.scratch()
		if err := w.provisionPersona(ctx, scratch); err != nil {
			// The published binding stands; a transient error must not silence every scenario on the persona.
			p.carryRecovery(scratch)
			errs = append(errs, fmt.Errorf("persona %s: %w", spec.Name, err))
			continue
		}
		p.adopt(scratch)
	}
	return errors.Join(errs...)
}

func (w *World) Ready() bool {
	return w.Fixtures().Ready()
}

func (w *World) Fixtures() *Fixtures {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.fixtures
}

func (w *World) Persona(name string) (*Persona, bool) {
	p, ok := w.personas[name]
	return p, ok
}

// Personas lists personas in suite order.
func (w *World) Personas() []*Persona {
	out := make([]*Persona, 0, len(w.suite.Personas))
	for _, spec := range w.suite.Personas {
		out = append(out, w.personas[spec.Name])
	}
	return out
}

func (w *World) Ephemerals() *Ephemerals {
	return w.eph
}

// Tenant is the tenant and environment the API answered from; empty until a
// persona customer has been read or created.
func (w *World) Tenant() (tenantID, environmentID string) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.tenantID, w.environmentID
}

// SettingGap explains why the suite's value for a setting does not hold, or "".
func (w *World) SettingGap(key string) string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.settingGaps[key]
}

func (w *World) setSettingGap(key, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if reason == "" {
		delete(w.settingGaps, key)
		return
	}
	w.settingGaps[key] = reason
}

// SettingWrittenWithin reports a setting the probe wrote, and the API held,
// less than d ago.
func (w *World) SettingWrittenWithin(key string, d time.Duration) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	at, ok := w.settingWrittenAt[key]
	return ok && w.now().Sub(at) < d
}

func (w *World) markSettingWritten(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.settingWrittenAt[key] = w.now()
}

func (w *World) recordTenant(c *types.CustomerResponse) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c.TenantID != nil && *c.TenantID != "" {
		w.tenantID = *c.TenantID
	}
	if c.EnvironmentID != nil && *c.EnvironmentID != "" {
		w.environmentID = *c.EnvironmentID
	}
}

// SetClock replaces the clock that stamps ephemerals and activation dates.
func (w *World) SetClock(now func() time.Time) {
	w.now = now
}

func (w *World) info(ctx context.Context, msg string, kv ...any) {
	if w.lg != nil {
		w.lg.Info(ctx, msg, kv...)
	}
}
