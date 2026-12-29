package planversion

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// PlanVersion is one published change to a plan's prices. Subscriptions record the version they are on.
type PlanVersion struct {
	ID            string                    `json:"id"`
	PlanID        string                    `json:"plan_id"`
	Version       int                       `json:"version"`
	Audience      types.PlanVersionAudience `json:"audience"`
	PriceSequence int64                     `json:"price_sequence" activity:"drop"`
	PublishedAt   time.Time                 `json:"published_at"`
	PublishedBy   string                    `json:"published_by,omitempty"`
	EnvironmentID string                    `json:"environment_id"`
	types.BaseModel
}

// FromEnt converts an ent row to a PlanVersion; it returns nil for a nil row.
func FromEnt(e *ent.PlanVersion) *PlanVersion {
	if e == nil {
		return nil
	}

	return &PlanVersion{
		ID:            e.ID,
		PlanID:        e.PlanID,
		Version:       e.Version,
		Audience:      e.Audience,
		PriceSequence: e.PriceSequence,
		PublishedAt:   e.PublishedAt,
		PublishedBy:   e.PublishedBy,
		EnvironmentID: e.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// FromEntList converts ent rows to PlanVersions.
func FromEntList(list []*ent.PlanVersion) []*PlanVersion {
	out := make([]*PlanVersion, 0, len(list))
	for _, e := range list {
		out = append(out, FromEnt(e))
	}

	return out
}

// PriceChanges identifies the plan prices a version created or ended, for listing versions.
// Creating, ending and critically editing a price all move its sequence, so every price the version
// touched has its sequence in (AfterSequence, ThroughSequence]. Creating and ending both land a
// price there, so created_at tells them apart: every plan price write takes the plan lock before it
// sets created_at, and publishing a version takes the same lock, so a price written after the
// previous version is created after that version's published_at.
type PriceChanges struct {
	// AfterSequence is nil for a plan's first version, whose range starts at 0.
	AfterSequence   *int64
	ThroughSequence int64
	// PreviousPublishedAt is nil for a plan's first version, which counts every price in range as added.
	PreviousPublishedAt *time.Time
}

// NewPriceChanges returns the changes of version given the plan's version before it, nil for the first version.
func NewPriceChanges(version, previous *PlanVersion) PriceChanges {
	changes := PriceChanges{ThroughSequence: version.PriceSequence}
	if previous != nil {
		changes.AfterSequence = &previous.PriceSequence
		changes.PreviousPublishedAt = &previous.PublishedAt
	}

	return changes
}

func (c PriceChanges) contains(p *price.Price) bool {
	return p.Sequence > lo.FromPtr(c.AfterSequence) && p.Sequence <= c.ThroughSequence
}

// Added reports whether the version created the price. A price created with an end date counts as added.
func (c PriceChanges) Added(p *price.Price) bool {
	if !c.contains(p) {
		return false
	}

	return c.PreviousPublishedAt == nil || p.CreatedAt.After(*c.PreviousPublishedAt)
}

// Ended reports whether the version ended a price that an earlier version created.
func (c PriceChanges) Ended(p *price.Price) bool {
	if !c.contains(p) || p.EndDate == nil || c.PreviousPublishedAt == nil {
		return false
	}

	return !p.CreatedAt.After(*c.PreviousPublishedAt)
}
