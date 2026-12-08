package clickhouse

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBulkInsertMeterUsageEmptyIsNoop(t *testing.T) {
	r := &MeterUsageRepository{}
	require.NoError(t, r.BulkInsertMeterUsage(context.Background(), nil, 0))
	require.NoError(t, r.BulkInsertMeterUsage(context.Background(), nil, 5000))
}
