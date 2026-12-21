package v1

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsRollupConfigHTTP(t *testing.T) {
	h := NewAnalyticsRollupConfigHandler(service.NewAnalyticsRollupConfigService(&testutil.InMemoryRollupConfigStore{}, cache.NewInMemoryCache()))
	r := gin.New()
	r.Use(middleware.ErrorHandler())
	const path = "/analytics/rollup-config"
	r.POST(path, h.Create)
	r.GET(path, h.Get)
	r.PUT(path, h.Update)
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
	request("prod", "POST", `{"tenant_id":"other","environment_id":"test","enabled":true,"property_slots":{"f1":"project"}}`, 201)
	request("test", "GET", "", 404)
	require.Contains(t, request("prod", "GET", "", 200), `"environment_id":"prod"`)
	request("prod", "PUT", `{"enabled":false,"property_slots":{"f1":"project"}}`, 400)
	const update = `{"version":1,"enabled":false,"property_slots":{"f1":"project"}}`
	request("prod", "PUT", update, 200)
	request("prod", "PUT", update, 409)
	request("prod", "DELETE", "", 204)
	request("prod", "GET", "", 404)
}
