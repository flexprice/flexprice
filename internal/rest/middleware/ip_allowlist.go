package middleware

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/domain/secret"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

// abortIfIPDenied rejects keys used off-allowlist.
func abortIfIPDenied(c *gin.Context, enforce bool, log *logger.Logger, tenantID string, actor types.Actor, cidrs []string) bool {
	clientIP := c.ClientIP()
	if secret.IPAllowed(cidrs, clientIP) {
		return false
	}
	fields := []interface{}{
		"secret_id", actor.ID,
		"tenant_id", tenantID,
		"client_ip", clientIP,
		"enforced", enforce,
	}
	// Forwarded header ignored: trusted_proxies misconfigured.
	if c.GetHeader("X-Forwarded-For") != "" && clientIP == c.RemoteIP() {
		log.Error(c.Request.Context(), "api key ip allowlist: client ip unresolved", fields...)
	} else {
		log.Warn(c.Request.Context(), "api key used from disallowed ip", fields...)
	}
	if !enforce {
		return false
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "request IP not allowed for this API key"})
	return true
}
