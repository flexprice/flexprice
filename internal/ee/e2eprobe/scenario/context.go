package scenario

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/inbox"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/ledger"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/logger"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/world"
	"github.com/shopspring/decimal"
)

var (
	moneyTolerance    = decimal.RequireFromString("0.01")
	quantityTolerance = decimal.RequireFromString("0.0001")
)

// Context is one run's view of the world plus the mismatches it collects, so
// a scenario reports every wrong value rather than the first.
type Context struct {
	deps       Deps
	persona    *world.Persona
	scenario   string
	attrs      map[string]string
	mismatches []string
	needs      []string
}

func NewContext(d Deps, p *world.Persona, scenarioName string) *Context {
	c := &Context{deps: d, persona: p, scenario: scenarioName, attrs: map[string]string{"scenario": scenarioName}}
	if p != nil {
		c.attrs["persona"] = p.Name()
		c.attrs["external_customer_id"] = p.ExternalID()
	}
	return c
}

func (c *Context) Persona() *world.Persona { return c.persona }
func (c *Context) World() *world.World     { return c.deps.World }
func (c *Context) Client() e2eprobe.Client { return c.deps.Client }
func (c *Context) Ledger() *ledger.Ledger  { return c.deps.Ledger }
func (c *Context) Inbox() *inbox.Inbox     { return c.deps.Inbox }
func (c *Context) Suite() *suite.Suite     { return c.deps.Suite }
func (c *Context) Logger() *logger.Logger  { return c.deps.Logger }
func (c *Context) RunID() string           { return c.deps.RunID }
func (c *Context) Tick() time.Duration     { return c.deps.Tick }
func (c *Context) Now() time.Time          { return c.deps.now() }
func (c *Context) StartedAt() time.Time    { return c.deps.StartedAt }
func (c *Context) Scenario() string        { return c.scenario }

// Clone stamps a throwaway customer from the bound persona.
func (c *Context) Clone(ctx context.Context) (*world.Ephemeral, error) {
	if c.persona == nil {
		return nil, errors.New("scenario: a tenant-level context has no persona to clone")
	}
	return c.deps.World.Clone(ctx, c.persona, c.scenario)
}

// Money compares amounts to the cent.
func (c *Context) Money(label string, want, got decimal.Decimal) {
	if want.Sub(got).Abs().GreaterThan(moneyTolerance) {
		c.mismatches = append(c.mismatches, fmt.Sprintf("%s: want %s, got %s", label, want.StringFixed(2), got.StringFixed(2)))
	}
}

// Quantity compares usage at full precision.
func (c *Context) Quantity(label string, want, got decimal.Decimal) {
	if want.Sub(got).Abs().GreaterThan(quantityTolerance) {
		c.mismatches = append(c.mismatches, fmt.Sprintf("%s: want %s, got %s", label, want.String(), got.String()))
	}
}

func (c *Context) Count(label string, want, got int) {
	if want != got {
		c.mismatches = append(c.mismatches, fmt.Sprintf("%s: want %d, got %d", label, want, got))
	}
}

func (c *Context) Truth(label string, ok bool) {
	if !ok {
		c.mismatches = append(c.mismatches, label)
	}
}

func (c *Context) Attr(k, v string) {
	c.attrs[k] = v
}

func (c *Context) copyAttrs() map[string]string {
	out := make(map[string]string, len(c.attrs))
	for k, v := range c.attrs {
		out[k] = v
	}
	return out
}

// Need records a setup item the tenant or the probe's wiring lacks; fix says
// what an operator configures. Needs alone make a setup result; a product
// mismatch recorded on the same run outranks them.
func (c *Context) Need(what string, ok bool, fix string) {
	if !ok {
		c.needs = append(c.needs, what+"; "+fix)
	}
}

// Result passes when nothing mismatched, else fails at step with every line.
func (c *Context) Result(step string) e2eprobe.Result {
	switch {
	case len(c.mismatches) > 0:
		lines := append(append([]string(nil), c.mismatches...), c.needs...)
		return e2eprobe.Mismatch(step, lines, c.copyAttrs())
	case len(c.needs) > 0:
		return e2eprobe.SetupNeeded(step, c.needs, c.copyAttrs())
	}
	r := e2eprobe.Pass()
	r.Attrs = c.copyAttrs()
	return r
}

// Blocked reports a run that cannot judge the product until an operator wires something up.
func (c *Context) Blocked(step, reason string) e2eprobe.Result {
	return e2eprobe.SetupNeeded(step, []string{reason}, c.copyAttrs())
}

// SkipForSetup reports a run that could not judge its last step until setup
// another scenario reports is done: an open incident stays, saying so, without
// reminders, and the skip never becomes a coverage incident.
func (c *Context) SkipForSetup(step, reason string) e2eprobe.Result {
	r := c.Skip(step, reason)
	r.Setup = true
	return r
}

func (c *Context) Skip(step, reason string) e2eprobe.Result {
	r := e2eprobe.Skip(step, reason)
	r.Attrs = c.copyAttrs()
	return r
}

func (c *Context) Fail(step string, err error) e2eprobe.Result {
	return e2eprobe.Fail(step, err, c.copyAttrs())
}
