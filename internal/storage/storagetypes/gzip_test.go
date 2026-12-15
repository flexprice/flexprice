package storagetypes_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"testing"

	"github.com/flexprice/flexprice/internal/storage/storagetypes"
	"github.com/stretchr/testify/require"
)

func TestGzipRoundTrip(t *testing.T) {
	for name, in := range map[string][]byte{
		"empty": {},
		"csv":   []byte("a,b\n1,2\n"),
	} {
		t.Run(name, func(t *testing.T) {
			zipped, err := storagetypes.Gzip(in)
			require.NoError(t, err)

			r, err := gzip.NewReader(bytes.NewReader(zipped))
			require.NoError(t, err)
			out, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, in, out)
		})
	}
}
