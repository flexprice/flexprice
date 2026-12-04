package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCORSAutomationPatchPreflight(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, method := range []string{http.MethodPatch, http.MethodPost, http.MethodGet} {
		t.Run(method, func(t *testing.T) {
			router := gin.New()
			router.Use(CORSMiddleware)
			router.OPTIONS("/v1/automations/auto_1", func(c *gin.Context) { t.Fatal("preflight should not reach a business handler") })
			req := httptest.NewRequest(http.MethodOptions, "/v1/automations/auto_1", nil)
			req.Header.Set("Origin", "https://console.example.test")
			req.Header.Set("Access-Control-Request-Method", method)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, http.StatusOK, response.Code)
			require.Contains(t, strings.Split(response.Header().Get("Access-Control-Allow-Methods"), ", "), method)
		})
	}
}
