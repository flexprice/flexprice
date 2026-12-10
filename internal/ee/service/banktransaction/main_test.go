package banktransaction

import (
	"os"
	"testing"
)

// TestMain lets the test binary act as the legacy .xls reader that LegacyXLSReader starts.
func TestMain(m *testing.M) {
	RunXLSChildIfRequested()
	os.Exit(m.Run())
}
