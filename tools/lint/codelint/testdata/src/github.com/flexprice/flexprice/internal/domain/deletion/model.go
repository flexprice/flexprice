package deletion

import (
	db "github.com/flexprice/flexprice/ent"
	values "github.com/flexprice/flexprice/internal/types"
)

type local struct{ State string }

func CategoryFromEnt(row *db.Deletion, other local) {
	_ = values.DeletionState(row.State) // want "warning: CL013: .*Deletion.State.*GoType.*types.DeletionState"
	_ = values.DeletionState(row.Typed)
	_ = values.DeletionState(other.State)
	_ = values.Reference(row.Reference)
	_ = values.Status(row.Status)
}

func FromEnt(row db.Deletion) values.DeletionState {
	return values.DeletionState( // want "warning: CL013: .*Deletion.State.*lines 19-21"
		row.State,
	)
}

func FromRequest(row *db.Deletion) values.DeletionState {
	return values.DeletionState(row.State)
}
