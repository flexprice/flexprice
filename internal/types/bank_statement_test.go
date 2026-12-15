package types

import (
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/require"
)

func TestStatementEnumsValidate(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"known column", StatementColumnPayer.Validate(), false},
		{"unknown column", StatementColumn("nickname").Validate(), true},
		{"empty column", StatementColumn("").Validate(), true},
		{"day first", StatementDateOrderDayFirst.Validate(), false},
		{"month first", StatementDateOrderMonthFirst.Validate(), false},
		{"unknown date order", StatementDateOrder("year_first").Validate(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantErr {
				require.True(t, ierr.IsValidation(tt.err))
				return
			}
			require.NoError(t, tt.err)
		})
	}
}
