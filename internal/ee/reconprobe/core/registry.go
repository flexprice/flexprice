package core

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// RegisteredCheck pairs a Check implementation with its active Policy.
type RegisteredCheck struct {
	Check  Check
	Policy Policy
}

// Registry holds all registered reconciliation checks and their effective policies.
type Registry struct {
	mu     sync.RWMutex
	checks map[string]RegisteredCheck
}

// NewRegistry returns an empty Check registry.
func NewRegistry() *Registry {
	return &Registry{
		checks: make(map[string]RegisteredCheck),
	}
}

// Register registers a Check using its DefaultPolicy().
func (r *Registry) Register(c Check) error {
	if c == nil {
		return errors.New("core: cannot register nil check")
	}
	return r.RegisterWithPolicy(c, c.DefaultPolicy())
}

// RegisterWithPolicy registers a Check with an explicit Policy override.
func (r *Registry) RegisterWithPolicy(c Check, p Policy) error {
	if c == nil {
		return errors.New("core: cannot register nil check")
	}
	rawName := c.Name()
	name := strings.TrimSpace(rawName)
	if name == "" {
		return errors.New("core: check name must not be empty")
	}
	if rawName != name {
		return fmt.Errorf("core: check name %q must not have leading or trailing whitespace", rawName)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.checks[name]; exists {
		return fmt.Errorf("core: check %q already registered", name)
	}
	r.checks[name] = RegisteredCheck{Check: c, Policy: p}
	return nil
}

// SetPolicy updates the active Policy for an already-registered Check.
func (r *Registry) SetPolicy(name string, p Policy) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rc, ok := r.checks[name]
	if !ok {
		return fmt.Errorf("core: check %q not registered", name)
	}
	rc.Policy = p
	r.checks[name] = rc
	return nil
}

// Get returns the Check and Policy registered under name.
func (r *Registry) Get(name string) (Check, Policy, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rc, ok := r.checks[name]
	if !ok {
		return nil, Policy{}, false
	}
	return rc.Check, rc.Policy, true
}

// List returns all registered checks sorted deterministically by name.
func (r *Registry) List() []RegisteredCheck {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.checks))
	for name := range r.checks {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]RegisteredCheck, 0, len(names))
	for _, name := range names {
		out = append(out, r.checks[name])
	}
	return out
}

// Names returns the sorted names of all registered checks.
func (r *Registry) Names() []string {
	list := r.List()
	names := make([]string, len(list))
	for i, rc := range list {
		names[i] = rc.Check.Name()
	}
	return names
}
