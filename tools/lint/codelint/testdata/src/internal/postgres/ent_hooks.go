package postgres

import "time"

// The ent hook is one of the four boundaries that hold the precision contract.
func truncateForStorage(at time.Time) time.Time {
	return at.Truncate(time.Microsecond)
}
