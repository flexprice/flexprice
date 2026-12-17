package service

import (
	"context"
	"time"
)

// sleepCtx waits for d or returns the context error if canceled first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	// Both channels may be ready when the goroutine resumes.
	return ctx.Err()
}
