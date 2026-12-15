package kafka

import (
	"github.com/Shopify/sarama"
	"github.com/ThreeDotsLabs/watermill"
	"github.com/ThreeDotsLabs/watermill-kafka/v2/pkg/kafka"
	"github.com/flexprice/flexprice/internal/config"
	mainkafka "github.com/flexprice/flexprice/internal/kafka"
	"github.com/flexprice/flexprice/internal/types"
)

type Producer struct {
	*kafka.Publisher
}

func NewProducer(cfg *config.Configuration) (*Producer, error) {
	// enableDebugLogs allows watermill DEBUG messages in debug mode.
	// TRACE is never enabled — it logs every individual message sent/received, which is too noisy.
	enableDebugLogs := cfg.Logging.Level == types.LogLevelDebug

	saramaConfig, err := producerSaramaConfig(cfg)
	if err != nil {
		return nil, err
	}

	publisher, err := kafka.NewPublisher(
		kafka.PublisherConfig{
			Brokers:               cfg.Kafka.Brokers,
			Marshaler:             kafka.DefaultMarshaler{},
			OverwriteSaramaConfig: saramaConfig,
		},
		watermill.NewStdLogger(enableDebugLogs, false),
	)
	if err != nil {
		return nil, err
	}

	return &Producer{Publisher: publisher}, nil
}

func producerSaramaConfig(cfg *config.Configuration) (*sarama.Config, error) {
	saramaConfig, err := GetSaramaConfig(cfg)
	if err != nil {
		return nil, err
	}

	saramaConfig.Producer.Return.Successes = true
	saramaConfig.Producer.Return.Errors = true

	codec, err := mainkafka.ParseCompression(cfg.Kafka.Compression)
	if err != nil {
		return nil, err
	}
	saramaConfig.Producer.Compression = codec
	return saramaConfig, nil
}
