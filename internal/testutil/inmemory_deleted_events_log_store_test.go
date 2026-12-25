package testutil

import (
	"github.com/flexprice/flexprice/internal/domain/events"
)

var _ events.DeletedEventsLogRepository = (*InMemoryDeletedEventsLogStore)(nil)
