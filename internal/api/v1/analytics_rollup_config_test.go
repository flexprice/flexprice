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

	const mapping = `{"property_mappings":[{"column":"property_1","event_property":"project"}]}`
	request("prod", "POST", `{"property_mappings":{"property_1":"project"}}`, 400)
	request("prod", "POST", `{"property_mappings":[
   {"column":"property_1","event_property":"project"},
   {"column":"property_1","event_property":"team"}
 ]}`, 400)

	request("prod", "POST", `{"tenant_id":"other","environment_id":"test","property_mappings":[
   {"column":"property_1","event_property":"project"}
 ]}`, 201)
	request("prod", "POST", mapping, 200)
	request("test", "GET", "", 404)

	body := request("prod", "GET", "", 200)
	require.Contains(t, body, `"environment_id":"prod"`)
	require.Contains(t, body, `"property_mappings":[{"column":"property_1","event_property":"project"}]`)

	request("prod", "PUT", mapping, 404)
	request("prod", "POST", `{"property_mappings":[
   {"column":"property_1","event_property":"project"},
   {"column":"property_2","event_property":"team"}
 ]}`, 409)

	request("prod", "DELETE", "", 204)
	request("prod", "GET", "", 404)
	request("prod", "POST", mapping, 200)
}
