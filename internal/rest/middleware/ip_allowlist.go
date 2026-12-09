package middleware

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/flexprice/flexprice/internal/domain/secret"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

// ConfigureClientIP sets how gin resolves ClientIP.
func ConfigureClientIP(r *gin.Engine, trustedProxies []string) error {
	if err := validateTrustedProxies(trustedProxies); err != nil {
		return err
	}
	r.RemoteIPHeaders = []string{"X-Forwarded-For"}
	return r.SetTrustedProxies(trustedProxies)
}

// /0 lets anyone spoof XFF.
func validateTrustedProxies(entries []string) error {
	for _, entry := range entries {
		if !strings.Contains(entry, "/") {
			if _, err := netip.ParseAddr(entry); err != nil {
				return fmt.Errorf("invalid trusted proxy %q: %w", entry, err)
			}
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return fmt.Errorf("invalid trusted proxy %q: %w", entry, err)
		}
		if prefix.Bits() == 0 {
			return fmt.Errorf("trusted proxy %q trusts every address", entry)
		}
	}
	return nil
}

// abortIfIPDenied rejects keys used off-allowlist.
func abortIfIPDenied(c *gin.Context, log *logger.Logger, tenantID string, actor types.Actor, cidrs []string) bool {
	clientIP := c.ClientIP()
	if secret.IPAllowed(cidrs, clientIP) {
		return false
	}
	ctx := c.Request.Context()
	// Forwarded header ignored: trusted_proxies misconfigured.
	if c.GetHeader("X-Forwarded-For") != "" && clientIP == c.RemoteIP() {
		log.Error(ctx, "api key ip allowlist: client ip unresolved",
			"error", "x-forwarded-for ignored; check server.trusted_proxies",
			"secret_id", actor.ID, "tenant_id", tenantID, "client_ip", clientIP)
	} else {
		log.Info(ctx, "api key used from disallowed ip",
			"secret_id", actor.ID, "tenant_id", tenantID, "client_ip", clientIP)
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("request IP %s is not allowed for this API key", clientIP)})
	return true
}
