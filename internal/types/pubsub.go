package types

import "github.com/flexprice/flexprice/internal/pubsub"

type WalletBalanceAlertPubSub struct {
	pubsub.PubSub
}

// IntegrationEventsPubSub is a named wrapper around pubsub.PubSub so FX can
// inject it independently from the webhook consumer's pubsub.PubSub.
type IntegrationEventsPubSub struct {
	pubsub.PubSub
}

// ActivityPubSub carries activity log messages.
type ActivityPubSub struct {
	pubsub.PubSub
}

// EmailEventsPubSub consumes webhook.topic under the email-events consumer group.
type EmailEventsPubSub struct {
	pubsub.PubSub
}

// UsageBenchmarkPubSub carries sampled reads compared on both usage paths by the benchmark consumer.
type UsageBenchmarkPubSub struct {
	pubsub.PubSub
}

// UsageBenchmarkSource names what a usage benchmark message samples; the benchmark consumer routes on it.
type UsageBenchmarkSource string

// UsageBenchmarkSourceWalletBalance is a wallet balance read of a tenant served from the usage rollup.
const UsageBenchmarkSourceWalletBalance UsageBenchmarkSource = "wallet_balance"
