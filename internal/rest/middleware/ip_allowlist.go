package middleware

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/domain/secret"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

const ginKeyAPIKeyAllowlist = "api_key_ip_allowlist"

type apiKeyAllowlist struct {
	secretID string
	cidrs    []string
}

func setAPIKeyAllowedCIDRs(c *gin.Context, actor types.Actor, cidrs []string) {
	if len(cidrs) == 0 {
		return
	}
	c.Set(ginKeyAPIKeyAllowlist, apiKeyAllowlist{secretID: actor.ID, cidrs: cidrs})
}

// APIKeyIPAllowlist blocks unlisted client IPs.
func APIKeyIPAllowlist(log *logger.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		v, ok := c.Get(ginKeyAPIKeyAllowlist)
		if !ok {
			c.Next()
			return
		}
		allow := v.(apiKeyAllowlist)
		clientIP := c.ClientIP()
		if secret.IPAllowed(allow.cidrs, clientIP) {
			c.Next()
			return
		}
		log.Warn(c.Request.Context(), "api key used from disallowed ip",
			"secret_id", allow.secretID,
			"tenant_id", types.GetTenantID(c.Request.Context()),
			"client_ip", clientIP,
		)
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "request IP not allowed for this API key"})
	}
}
