package engine

import (
	"slices"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/types"
)

// Entities returns the sorted entities the definition's actions write.
func (def *Definition) Entities(c *actions.Catalog) []types.Entity {
	var out []types.Entity
	for _, s := range def.Steps {
		a, err := c.Lookup(s.Action)
		if err != nil {
			continue
		}
		for _, e := range a.Entities {
			if !slices.Contains(out, e) {
				out = append(out, e)
			}
		}
	}

	slices.Sort(out)
	return out
}
