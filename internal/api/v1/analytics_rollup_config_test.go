package v1

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsRollupConfigHTTP(t *testing.T) {
	h := NewAnalyticsRollupConfigHandler(service.NewAnalyticsRollupConfigService(&testutil.InMemoryRollupConfigStore{}))
	r := gin.New()
	r.Use(middleware.ErrorHandler())
	const path = "/analytics/rollup-config"
	r.POST(path, h.Create)
	r.GET(path, h.Get)
	r.DELETE(path, h.Delete)
	request := func(env, method, body string, want int) string {
		t.Helper()
		ctx := types.SetEnvironmentID(context.WithValue(context.Background(), types.CtxTenantID, "trusted"), env)
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, want, w.Code, w.Body.String())
		return w.Body.String()
	}
	request("prod", "POST", `{"tenant_id":"other","environment_id":"test","property_slots":{"property_1":"project"}}`, 201)
	const mapping = `{"property_slots":{"property_1":"project"}}`
	request("prod", "POST", mapping, 200)
	request("test", "GET", "", 404)
	require.Contains(t, request("prod", "GET", "", 200), `"environment_id":"prod"`)
	request("prod", "PUT", `{"version":1,"property_slots":{"property_1":"project"}}`, 404)
	request("prod", "POST", `{"property_slots":{"property_1":"project","property_2":"team"}}`, 409)
	request("prod", "DELETE", "", 204)
	request("prod", "GET", "", 404)
	request("prod", "POST", mapping, 200)
}
