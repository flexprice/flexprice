package storagetypes

import (
	"bytes"
	"compress/gzip"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// Gzip compresses data in memory.
func Gzip(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		return nil, ierr.WithError(err).WithHint("failed to compress data").Mark(ierr.ErrSystem)
	}
	if err := gz.Close(); err != nil {
		return nil, ierr.WithError(err).WithHint("failed to close gzip writer").Mark(ierr.ErrSystem)
	}
	return buf.Bytes(), nil
}
