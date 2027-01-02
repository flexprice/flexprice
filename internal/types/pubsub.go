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

// ARREventsPubSub consumes webhook.topic under the arr-events consumer group.
type ARREventsPubSub struct {
	pubsub.PubSub
}

// AccountingEventsPubSub consumes webhook.topic under the accounting-events consumer group.
type AccountingEventsPubSub struct {
	pubsub.PubSub
}

// DunningThreadEventsPubSub consumes webhook.topic under the dunning-thread-events consumer group.
type DunningThreadEventsPubSub struct {
	pubsub.PubSub
}

// UsageBenchmarkPubSub carries sampled reads compared on both usage paths by the benchmark consumer.
type UsageBenchmarkPubSub struct {
	pubsub.PubSub
}
