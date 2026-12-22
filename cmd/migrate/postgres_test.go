package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPendingConcurrentIndexes(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"1_applied.sql":   "-- migrate:up transaction:false\nCREATE INDEX CONCURRENTLY idx_applied ON t (a);\n",
		"2_quoted.sql":    "-- migrate:up transaction:false\nCREATE INDEX CONCURRENTLY \"idx_quoted\"\n  ON \"t\" (\"a\");\n",
		"3_unique.sql":    "-- migrate:up transaction:false\nCREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_unique ON t (a);\n",
		"4_comment.sql":   "-- migrate:up\n-- CREATE INDEX CONCURRENTLY idx_comment ON t (a);\nSELECT 1;\n",
		"5_down.sql":      "-- migrate:up transaction:false\nDROP INDEX CONCURRENTLY idx_down;\n-- migrate:down transaction:false\nCREATE INDEX CONCURRENTLY idx_down ON t (a);\n",
		"6_plain_idx.sql": "-- migrate:up\nCREATE INDEX idx_plain ON t (a);\n",
	}
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}

	pending, err := pendingConcurrentIndexes(dir, map[string]bool{"1": true})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"idx_quoted": true, "idx_unique": true}, pending)
}
