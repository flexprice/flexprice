package billing

import (
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

var editableStatuses = []types.ReminderStatus{types.ReminderStatusPending, types.ReminderStatusHeld} // want "CL008: `editableStatuses` is a set of types.ReminderStatus values; put it beside the type in internal/types, as a predicate method on the type or an exported var there"

var boardColumns = map[types.ReminderStatus]bool{types.ReminderStatusPending: true} // want "CL008: `boardColumns` is a set of types.ReminderStatus values"

var columnsByStatus = map[types.ReminderStatus]string{types.ReminderStatusPending: "todo"}

var defaultFilter = types.Filter{Statuses: []types.ReminderStatus{types.ReminderStatusPending}}

func isTenantLevel(status types.ReminderStatus) bool { // want "CL008: `isTenantLevel` asks a question of types.ReminderStatus; make it a method on the type in internal/types"
	return status == types.ReminderStatusPending
}

func sameStatus(a, b types.ReminderStatus) bool {
	return a == b
}

func hasLimit(filter types.Filter) bool {
	return filter.Limit > 0
}

func describe(status types.ReminderStatus) string {
	return string(status)
}

func usesInlineSet(status types.ReminderStatus, limit int) bool {
	if limit == 0 {
		return false
	}
	return lo.Contains([]types.ReminderStatus{types.ReminderStatusPending, types.ReminderStatusHeld}, status) // want "CL008: inline set of types.ReminderStatus values; ask the type"
}

func usesMethod(status types.ReminderStatus, limit int) bool {
	return limit > 0 && status.IsEditable()
}

func filterArgumentIsFine(status types.ReminderStatus) types.Filter {
	return types.Filter{Statuses: []types.ReminderStatus{status}}
}

var openStatuses = []types.ReminderStatus{ // want "CL008: `openStatuses` is a set of types.ReminderStatus values; put it beside the type in internal/types, as a predicate method on the type or an exported var there \\(lines 47-50\\)"
	types.ReminderStatusPending,
	types.ReminderStatusHeld,
}

func classify(status types.ReminderStatus) (editable, terminal bool) {
	return status.IsEditable(), status == types.ReminderStatusSent
}

func usesExplicitTypeArgument(status types.ReminderStatus, limit int) bool {
	return limit > 0 && lo.Contains[types.ReminderStatus]([]types.ReminderStatus{types.ReminderStatusPending, types.ReminderStatusHeld}, status) // want "CL008: inline set of types.ReminderStatus values"
}

func usesMultilineInlineSet(status types.ReminderStatus, limit int) bool {
	return limit > 0 && lo.Contains([]types.ReminderStatus{ // want "CL008: inline set of types.ReminderStatus values; ask the type \\(`v.IsSomething\\(\\)`\\) or name the set beside it in internal/types \\(lines 61-64\\)"
		types.ReminderStatusPending,
		types.ReminderStatusHeld,
	}, status)
}
