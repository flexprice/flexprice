package sample

import "time"

func truncates(at time.Time) time.Time {
	return at.Truncate(time.Microsecond) // want `CL005: business code never truncates instants`
}

func roundsToSecond(at time.Time) time.Time {
	return at.Truncate(time.Second)
}

func truncatesThroughPointer(at *time.Time) time.Time {
	return at.Truncate(time.Microsecond) // want `CL005: business code never truncates instants`
}

type stamp struct{ time.Time }

func truncatesPromoted(s stamp) time.Time {
	return s.Truncate(time.Microsecond) // want `CL005: business code never truncates instants`
}

func truncatesAcrossLines(at time.Time) time.Time {
	return at.Truncate( // want `CL005: business code never truncates instants.*\(lines \d+-\d+\)`
		time.Microsecond,
	)
}

func roundsDuration(elapsed time.Duration) time.Duration {
	return elapsed.Truncate(time.Microsecond)
}

func suppressedTruncate(at time.Time) time.Time {
	//lint:ignore CL005 this adapter writes straight to a legacy table with no ent hook
	return at.Truncate(time.Microsecond)
}
