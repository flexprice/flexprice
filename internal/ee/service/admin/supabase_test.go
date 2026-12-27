package admin

import (
	"errors"
	"net/http"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/nedpals/supabase-go"
	"github.com/stretchr/testify/assert"
)

func TestSupabaseError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want func(error) bool
	}{
		{name: "supabase unreachable", err: errors.New("dial tcp: connection refused"), want: ierr.IsSystem},
		{name: "conflict", err: &supabase.ErrorResponse{Code: http.StatusConflict, Message: "conflict"}, want: ierr.IsAlreadyExists},
		{name: "supabase failure", err: &supabase.ErrorResponse{Code: http.StatusInternalServerError, Message: "boom"}, want: ierr.IsSystem},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.True(t, tc.want(supabaseError(tc.err, "owner@acme.com")))
		})
	}
}
