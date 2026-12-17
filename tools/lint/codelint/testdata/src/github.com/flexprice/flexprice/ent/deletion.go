package ent

import "github.com/flexprice/flexprice/internal/types"

type Deletion struct {
	State     string
	Status    string
	Reference string
	Typed     types.DeletionState
}
