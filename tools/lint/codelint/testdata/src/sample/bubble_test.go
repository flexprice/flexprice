package sample

import (
	"testing"
	"testing/synctest"
	"time"
)

// The bubble's clock always starts at the same date, for the helpers called inside it too.
func TestBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_ = time.Now().AddDate(0, 1, 0)
		_ = nextMonth()
	})
}

func nextMonth() time.Time { return time.Now().AddDate(0, 1, 0) }
