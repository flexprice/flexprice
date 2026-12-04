package types

import (
	"context"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// PlaybooksConfig controls scheduling and customer-email review across a tenant's environments.
type PlaybooksConfig struct {
	Timezone     string `json:"timezone"`
	SendTime     string `json:"send_time"`
	ReviewPolicy string `json:"review_policy"`
}

// Validate checks the calendar, local sending time and review policy.
func (c PlaybooksConfig) Validate() error {
	if _, err := time.LoadLocation(c.Timezone); err != nil || c.Timezone == "" || c.Timezone == "Local" {
		return ierr.NewError("invalid playbook timezone").WithHint("Use an IANA timezone, such as Asia/Kolkata or UTC").Mark(ierr.ErrValidation)
	}
	if t, err := time.Parse("15:04", c.SendTime); err != nil || t.Format("15:04") != c.SendTime {
		return ierr.NewError("invalid playbook send time").WithHint("Use a local time in HH:MM format").Mark(ierr.ErrValidation)
	}
	switch c.ReviewPolicy {
	case "per_step", "always_review", "automatic":
		return nil
	default:
		return ierr.NewError("invalid playbook review policy").WithHint("Use per_step, always_review or automatic").Mark(ierr.ErrValidation)
	}
}

// Location returns the configured calendar location; callers validate configuration at ingress.
func (c PlaybooksConfig) Location() *time.Location {
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil || loc == nil {
		return time.UTC
	}
	return loc
}

// Day returns midnight on t's date in the tenant calendar.
func (c PlaybooksConfig) Day(t time.Time) time.Time {
	t = t.In(c.Location())
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// DueAt returns the configured local sending time on a due-date-relative calendar day.
func (c PlaybooksConfig) DueAt(due time.Time, offset int) time.Time {
	d := c.Day(due).AddDate(0, 0, offset)
	t, _ := time.Parse("15:04", c.SendTime)
	dueAt := time.Date(d.Year(), d.Month(), d.Day(), t.Hour(), t.Minute(), 0, 0, d.Location())
	// A spring-forward gap may normalize backward. Move it forward by the missing wall time instead.
	requested := time.Date(d.Year(), d.Month(), d.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
	wall := time.Date(dueAt.Year(), dueAt.Month(), dueAt.Day(), dueAt.Hour(), dueAt.Minute(), 0, 0, time.UTC)
	if wall.Before(requested) {
		dueAt = dueAt.Add(requested.Sub(wall))
	}
	return dueAt
}

// AutoSend resolves the tenant's policy over a step's sending preference.
func (c PlaybooksConfig) AutoSend(step bool) bool {
	switch c.ReviewPolicy {
	case "always_review":
		return false
	case "automatic":
		return true
	default:
		return step
	}
}

type playbookConfigContextKey struct{}

// WithPlaybooksConfig carries the resolved tenant calendar through a scheduler pass.
func WithPlaybooksConfig(ctx context.Context, cfg PlaybooksConfig) context.Context {
	return context.WithValue(ctx, playbookConfigContextKey{}, cfg)
}

// PlaybooksConfigFromContext returns the pass calendar, or the legacy UTC calendar for unscoped helpers.
func PlaybooksConfigFromContext(ctx context.Context) PlaybooksConfig {
	if cfg, ok := ctx.Value(playbookConfigContextKey{}).(PlaybooksConfig); ok {
		return cfg
	}
	return PlaybooksConfig{Timezone: "UTC", SendTime: "00:00", ReviewPolicy: "per_step"}
}

// DaysBetween counts local calendar dates without treating a DST day as 24 hours.
func (c PlaybooksConfig) DaysBetween(from, to time.Time) int {
	a, b := from.In(c.Location()), to.In(c.Location())
	ad := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	bd := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return int(bd.Sub(ad) / (24 * time.Hour))
}
