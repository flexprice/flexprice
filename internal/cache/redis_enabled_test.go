package cache

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A *Redis whose client failed to start is nil; held in the interface it must stay safe to call.
func TestRedisCache_NilIsDisabled(t *testing.T) {
	ctx := context.Background()
	var c *Redis
	var rc RedisCache = c
	assert.False(t, rc.IsEnabled())
	assert.NotPanics(t, func() {
		_, found := rc.Get(ctx, "k")
		assert.False(t, found)
		rc.Set(ctx, "k", "v", time.Minute)
		rc.Delete(ctx, "k")
		rc.DeleteBulk(ctx, []string{"k"})
		_, err := rc.GetHashBulk(ctx, []string{"k"})
		assert.Error(t, err)
	})
}
