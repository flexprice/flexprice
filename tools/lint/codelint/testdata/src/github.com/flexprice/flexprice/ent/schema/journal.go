package schema

import (
	f "entgo.io/ent/schema/field"
	"github.com/flexprice/flexprice/internal/types"
)

type JournalEntry struct{}

func (JournalEntry) Fields() []any {
	return []any{
		f.String("entry_status").
			Default("draft"). // want "warning: CL014: .*entry_status.*types.JournalEntryStatusDraft"
			NotEmpty(),
		f.Enum("mode").GoType(types.DeletionState("")).Default("pending"),   // want "warning: CL014: .*mode.*types.DeletionPending"
		f.String("choice").Default("held").GoType(types.ReminderStatus("")), // want "warning: CL014: .*choice.*types.ReminderStatusHeld"
		f.String("entry_status").Default(string(types.JournalEntryStatusDraft)),
		f.String("entry_status").Default("unknown"),
		f.String("entry_status").Default("closed"),
		f.String("entry_status").GoType(types.DeletionState("")).Default("draft"),
		f.String("description").Default("draft"),
		f.String("timezone").Default("UTC"),
		f.String("id").Default(""),
	}
}
