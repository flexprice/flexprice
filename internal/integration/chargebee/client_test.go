package chargebee

import (
	"errors"
	"net/http"
	"testing"

	"github.com/chargebee/chargebee-go/v3"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/assert"
)

func TestRequestError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		want     func(error) bool
		contains string
	}{
		{
			name:     "a rejected request is a validation error with Chargebee's reason",
			err:      &chargebee.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "currency USD is not enabled"},
			want:     ierr.IsValidation,
			contains: "currency USD is not enabled",
		},
		{
			name: "a taken id already exists",
			err:  &chargebee.Error{HTTPStatusCode: http.StatusBadRequest, APIErrorCode: "duplicate_entry", Msg: "already exists"},
			want: ierr.IsAlreadyExists,
		},
		{
			name: "a missing resource is not found",
			err:  &chargebee.Error{HTTPStatusCode: http.StatusNotFound, APIErrorCode: "resource_not_found", Msg: "not found"},
			want: ierr.IsNotFound,
		},
		{
			name: "a rate limit is retryable",
			err:  &chargebee.Error{HTTPStatusCode: http.StatusTooManyRequests, Msg: "too many requests"},
			want: ierr.IsTooManyRequests,
		},
		{
			name: "a server error is internal",
			err:  &chargebee.Error{HTTPStatusCode: http.StatusInternalServerError, Msg: "boom"},
			want: ierr.IsInternal,
		},
		{
			name: "a transport error is internal",
			err:  errors.New("dial tcp: i/o timeout"),
			want: ierr.IsInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := requestError(tt.err, "failed to create item price in Chargebee", "Failed to create item price in Chargebee")
			assert.True(t, tt.want(got), got.Error())
			assert.Contains(t, got.Error(), tt.contains)
		})
	}
}
