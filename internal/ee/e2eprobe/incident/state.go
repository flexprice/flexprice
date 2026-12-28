package incident

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
)

type IncidentKind string

const (
	KindFailure  IncidentKind = "failure"
	KindCoverage IncidentKind = "coverage"
	KindInfra    IncidentKind = "infra"
	// KindSetup is a tenant setting or probe wiring the suite expects and an
	// operator must provide; it opens at once and, like coverage, never pages:
	// the startup report and the digest list it.
	KindSetup IncidentKind = "setup"
)

// pages reports the kinds that send a message when they open: a product
// failure and the API-errors rollup. The others are the reports' business.
func pages(kind IncidentKind) bool {
	return kind == KindFailure || kind == KindInfra
}

type Incident struct {
	ID           string       `json:"id"`
	Key          Key          `json:"key"`
	Kind         IncidentKind `json:"kind"`
	OpenedAt     time.Time    `json:"opened_at"`
	LastNotified time.Time    `json:"last_notified"`
	Summary      string       `json:"summary"`
	Runs         int          `json:"runs"`
	// Verdict is the run that last judged the incident: its step, lines and
	// ids narrate every announcement and the digest. An API error or a skip in
	// between never replaces it, so what is reported is always a judgement.
	Verdict e2eprobe.Result `json:"verdict,omitzero"`
	// WaitingOn is the setup another scenario reports that the binding's last
	// run waited on; reminders pause while it is set and a judgement clears it.
	WaitingOn string `json:"waiting_on,omitempty"`
	// Revision counts reclassifications, so a delivery of an earlier kind
	// cannot stamp the current one as notified.
	Revision int `json:"revision,omitempty"`
	// Announced is set once an open was delivered; only an announced incident
	// sends a recovery, whatever kind it was reclassified to in between.
	Announced bool `json:"announced,omitempty"`
}

// recentRuns bounds the per-binding history: two days of a 10-minute cadence. A
// binding on a shorter interval keeps recentFor, so its day is whole.
const (
	recentRuns = 288
	recentFor  = 24 * time.Hour
)

// Run is one recorded run, the unit of the history behind /history and the
// dashboard; reasons are clipped so the state file stays small.
type Run struct {
	At         time.Time       `json:"at"`
	Status     e2eprobe.Status `json:"status"`
	Step       string          `json:"step,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Infra      bool            `json:"infra,omitempty"`
	Setup      bool            `json:"setup,omitempty"`
	Duration   time.Duration   `json:"duration,omitempty"`
	Mismatches int             `json:"mismatches,omitempty"`
	// Attrs are the ids a failing or skipping run touched (customer, invoice,
	// request id); a passing run keeps none.
	Attrs map[string]string `json:"attrs,omitempty"`
}

// BindingState is everything the tracker remembers about one binding.
type BindingState struct {
	Key           Key             `json:"key"`
	Consecutive   int             `json:"consecutive"`
	FailingSince  time.Time       `json:"failing_since,omitzero"`
	SkippingSince time.Time       `json:"skipping_since,omitzero"`
	LastRun       time.Time       `json:"last_run,omitzero"`
	Last          e2eprobe.Result `json:"last"`
	Runs          int             `json:"runs"`
	Passes        int             `json:"passes"`
	Incident      *Incident       `json:"incident,omitempty"`
	Recent        []Run           `json:"recent,omitempty"`
}

// remember appends a run and drops the oldest beyond the bound.
func (st *BindingState) remember(at time.Time, r e2eprobe.Result) {
	reason := r.Reason
	if len(reason) > 200 {
		reason = strings.ToValidUTF8(reason[:200], "")
	}
	run := Run{At: at, Status: r.Status, Step: r.Step, Reason: reason, Infra: r.Infra, Setup: r.Setup, Duration: r.Duration, Mismatches: len(r.Mismatches)}
	if r.Status != e2eprobe.StatusPass {
		run.Attrs = clipAttrs(r.Attrs)
	}
	st.Recent = append(st.Recent, run)
	drop := 0
	for len(st.Recent)-drop > recentRuns && at.Sub(st.Recent[drop].At) > recentFor {
		drop++
	}
	if drop > 0 {
		st.Recent = append([]Run(nil), st.Recent[drop:]...)
	}
}

// maxAttrLen bounds each attribute value a run record keeps.
const maxAttrLen = 500

func clipAttrs(attrs map[string]string) map[string]string {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string]string, len(attrs))
	for k, v := range attrs {
		if len(v) > maxAttrLen {
			v = v[:maxAttrLen] + "…"
		}
		out[k] = v
	}
	return out
}

// Resolution is a recovery message that was not delivered yet.
type Resolution struct {
	Incident Incident     `json:"incident"`
	Binding  BindingState `json:"binding"`
	ClosedAt time.Time    `json:"closed_at"`
}

// State is the snapshot persisted across restarts.
type State struct {
	Bindings map[string]*BindingState `json:"bindings"`
	Infra    *Incident                `json:"infra,omitempty"`
	// InfraSeen is when each binding last failed on infrastructure; it feeds the
	// rollup and survives restarts so an outage is not declared over on boot.
	InfraSeen       map[string]time.Time `json:"infra_seen,omitempty"`
	PendingResolved []Resolution         `json:"pending_resolved,omitempty"`
	SavedAt         time.Time            `json:"saved_at"`
}

func newState() *State {
	return &State{Bindings: map[string]*BindingState{}, InfraSeen: map[string]time.Time{}}
}

func (s *State) clone() State {
	out := State{Bindings: make(map[string]*BindingState, len(s.Bindings)), InfraSeen: make(map[string]time.Time, len(s.InfraSeen)), SavedAt: s.SavedAt}
	for k, v := range s.InfraSeen {
		out.InfraSeen[k] = v
	}
	for k, st := range s.Bindings {
		cp := st.clone()
		out.Bindings[k] = &cp
	}
	if s.Infra != nil {
		inc := s.Infra.clone()
		out.Infra = &inc
	}
	out.PendingResolved = make([]Resolution, len(s.PendingResolved))
	for i, r := range s.PendingResolved {
		r.Binding = r.Binding.clone()
		out.PendingResolved[i] = r
	}
	return out
}

// clone copies the binding so a snapshot shares no map or slice with the tracker.
func (st *BindingState) clone() BindingState {
	cp := *st
	cp.Last = cloneResult(st.Last)
	if st.Incident != nil {
		inc := st.Incident.clone()
		cp.Incident = &inc
	}
	cp.Recent = make([]Run, len(st.Recent))
	for i, run := range st.Recent {
		run.Attrs = maps.Clone(run.Attrs)
		cp.Recent[i] = run
	}
	return cp
}

func (inc *Incident) clone() Incident {
	cp := *inc
	cp.Verdict = cloneResult(inc.Verdict)
	return cp
}

func cloneResult(r e2eprobe.Result) e2eprobe.Result {
	r.Mismatches = append([]string(nil), r.Mismatches...)
	r.Attrs = maps.Clone(r.Attrs)
	return r
}

// Store persists tracker state so a restart keeps open incidents.
type Store interface {
	Load() (*State, error)
	Save(*State) error
}

// FileStore writes state as JSON at path; an empty path keeps it in memory.
func FileStore(path string) Store {
	if path == "" {
		return &memoryStore{}
	}
	return &fileStore{path: path}
}

type memoryStore struct {
	mu    sync.Mutex
	state *State
}

func (m *memoryStore) Load() (*State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == nil {
		return newState(), nil
	}
	cp := m.state.clone()
	return &cp, nil
}

func (m *memoryStore) Save(s *State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := s.clone()
	cp.SavedAt = time.Now()
	m.state = &cp
	return nil
}

type fileStore struct {
	path string
}

func (f *fileStore) Load() (*State, error) {
	data, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return nil, err
	}
	s := newState()
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	if s.Bindings == nil {
		s.Bindings = map[string]*BindingState{}
	}
	if s.InfraSeen == nil {
		s.InfraSeen = map[string]time.Time{}
	}
	return s, nil
}

// Save writes through a temp file and rename so a crash never leaves a torn file.
func (f *fileStore) Save(s *State) error {
	s.SavedAt = time.Now()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o750); err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}
