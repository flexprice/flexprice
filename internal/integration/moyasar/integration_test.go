//go:build integration

package moyasar

import (
	"os"
)

// Integration test configuration
// Run with: go test -tags=integration -v ./internal/integration/moyasar/... -run Integration
var (
	testSecretKey      = os.Getenv("MOYASAR_TEST_SECRET_KEY")
	testPublishableKey = os.Getenv("MOYASAR_TEST_PUBLISHABLE_KEY")
	testWebhookSecret  = os.Getenv("MOYASAR_TEST_WEBHOOK_SECRET")
	testBaseURL        = getEnvOrDefault("MOYASAR_TEST_BASE_URL", "https://api.moyasar.com/v1")
	testCallbackURL    = os.Getenv("MOYASAR_TEST_CALLBACK_URL")

	// Moyasar test cards
	testVisaCardApproved = "4111111111111111"
	testMadaCardApproved = "4201320111111010"
	testCardName         = "Test Cardholder"
	testCardMonth        = "12"
	testCardYear         = "2030"
	testCardCVC          = "123"
)

func getEnvOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}
