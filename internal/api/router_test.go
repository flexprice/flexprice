package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestNewEngine_ExternalIDWithEncodedSlash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := newEngine()
	engine.GET("/v1/customers/external/:external_id", func(c *gin.Context) {
		c.String(http.StatusOK, c.Param("external_id"))
	})
	engine.GET("/v1/customers/external/:external_id/subscriptions", func(c *gin.Context) {
		c.String(http.StatusOK, "subscriptions:"+c.Param("external_id"))
	})

	tests := []struct {
		name     string
		path     string
		wantCode int
		wantBody string
	}{
		{"encoded slash", "/v1/customers/external/rt-mutation-%2Fslash", http.StatusOK, "rt-mutation-/slash"},
		{"encoded slash nested route", "/v1/customers/external/a%2Fb/subscriptions", http.StatusOK, "subscriptions:a/b"},
		{"plain id", "/v1/customers/external/cust-123", http.StatusOK, "cust-123"},
		{"other encoded chars", "/v1/customers/external/a%20b%3Fc", http.StatusOK, "a b?c"},
		{"plus kept with encoded slash", "/v1/customers/external/a+b%2Fc", http.StatusOK, "a+b/c"},
		{"encoded plus", "/v1/customers/external/a%2Bb", http.StatusOK, "a+b"},
		{"plus without encoding", "/v1/customers/external/a+b", http.StatusOK, "a+b"},
		{"double-encoded slash decoded once", "/v1/customers/external/a%252Fb", http.StatusOK, "a%2Fb"},
		{"raw slash is not one segment", "/v1/customers/external/a/b", http.StatusNotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			assert.Equal(t, tt.wantCode, w.Code)
			if tt.wantCode == http.StatusOK {
				assert.Equal(t, tt.wantBody, w.Body.String())
			}
		})
	}
}
