package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubEnvironmentService struct {
	service.EnvironmentService

	allowed      string
	cloneChecked bool
}

func (s *stubEnvironmentService) GetEnvironment(_ context.Context, id string) (*dto.EnvironmentResponse, error) {
	if id != s.allowed {
		return nil, ierr.NewError("denied").Mark(ierr.ErrPermissionDenied)
	}
	return &dto.EnvironmentResponse{ID: id}, nil
}

func (s *stubEnvironmentService) CheckCloneAllowed(_ context.Context, _ ...string) error {
	s.cloneChecked = true
	return nil
}

// Target must be authorised before it is inspected.
func TestCloneEnvironment_AuthorisesTargetBeforeCloneCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stub := &stubEnvironmentService{allowed: "env_home"}
	h := NewEnvironmentHandler(stub, nil)

	var errs []*gin.Error
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Next()
		errs = c.Errors
	})
	r.POST("/environments/:id/clone", h.CloneEnvironment)

	body := strings.NewReader(`{"target_environment_id":"env_other"}`)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/environments/env_home/clone", body))

	require.Len(t, errs, 1)
	assert.True(t, ierr.IsPermissionDenied(errs[0].Err))
	assert.False(t, stub.cloneChecked)
}
