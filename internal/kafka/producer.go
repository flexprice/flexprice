package kafka

import (
	"fmt"
	"strings"
	"time"

	"github.com/Shopify/sarama"
	"github.com/ThreeDotsLabs/watermill"
	"github.com/ThreeDotsLabs/watermill-kafka/v2/pkg/kafka"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/types"
)

type Producer struct {
	*kafka.Publisher
}

// NewProducer builds the producer for this deployment's local Kafka cluster (cfg.Kafka) —
// the cluster it consumes from and always writes to.
func NewProducer(cfg *config.Configuration) (*Producer, error) {
	return newProducerForCluster(&cfg.Kafka, cfg.Logging.Level == types.LogLevelDebug)
}

// SecondaryProducer wraps the optional second-cluster producer so it can be provided
// through fx as a type distinct from the local *Producer. The embedded *Producer is nil
// when the second cluster is not write-enabled or not configured, in which case publishing
// is single-cluster (the wrapper itself is always non-nil so fx has a value to inject).
type SecondaryProducer struct {
	*Producer
}

// NewSecondaryProducer is the fx provider for the optional second Kafka cluster
// (cfg.KafkaSecondary). Dual-write is presence-based: it builds a real producer only when
// cfg.KafkaSecondary is configured, otherwise it returns an empty wrapper (nil inner) so it
// is always injectable. A configured cluster that fails to build is a boot-time error; a
// runtime outage of the second cluster is tolerated by the publish path (its failure is
// logged, not fatal). See infrastructure/docs/GCP-CUTOVER-STEPWISE.md.
func NewSecondaryProducer(cfg *config.Configuration) (*SecondaryProducer, error) {
	if cfg.KafkaSecondary == nil {
		return &SecondaryProducer{}, nil
	}
	producer, err := newProducerForCluster(cfg.KafkaSecondary, cfg.Logging.Level == types.LogLevelDebug)
	if err != nil {
		return nil, err
	}
	return &SecondaryProducer{Producer: producer}, nil
}

// ParseCompression maps a codec name to sarama.
func ParseCompression(s string) (sarama.CompressionCodec, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "none":
		return sarama.CompressionNone, nil
	case "gzip":
		return sarama.CompressionGZIP, nil
	case "snappy":
		return sarama.CompressionSnappy, nil
	case "lz4":
		return sarama.CompressionLZ4, nil
	case "zstd":
		return sarama.CompressionZSTD, nil
	}
	return sarama.CompressionNone, fmt.Errorf("invalid kafka compression %q", s)
}

// ParseRequiredAcks maps an acks name to sarama.
func ParseRequiredAcks(s string) (sarama.RequiredAcks, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "local", "1":
		return sarama.WaitForLocal, nil
	case "all", "-1":
		return sarama.WaitForAll, nil
	}
	return sarama.WaitForLocal, fmt.Errorf("invalid kafka required_acks %q", s)
}

func newProducerForCluster(kafkaCfg *config.KafkaConfig, enableDebugLogs bool) (*Producer, error) {
	// enableDebugLogs allows watermill DEBUG messages in debug mode.
	// TRACE is never enabled — it logs every individual message sent/received, which is too noisy.
	saramaConfig, err := GetSaramaConfig(kafkaCfg)
	if err != nil {
		return nil, err
	}

	// add producer configs
	saramaConfig.Producer.Return.Successes = true
	saramaConfig.Producer.Return.Errors = true
	acks, err := ParseRequiredAcks(kafkaCfg.RequiredAcks)
	if err != nil {
		return nil, err
	}
	saramaConfig.Producer.RequiredAcks = acks
	saramaConfig.Producer.Retry.Max = 10
	saramaConfig.Producer.Retry.Backoff = 500 * time.Millisecond
	saramaConfig.Metadata.Retry.Max = 5
	saramaConfig.Metadata.Retry.Backoff = 500 * time.Millisecond
	codec, err := ParseCompression(kafkaCfg.Compression)
	if err != nil {
		return nil, err
	}
	saramaConfig.Producer.Compression = codec

	publisher, err := kafka.NewPublisher(
		kafka.PublisherConfig{
			Brokers:               kafkaCfg.Brokers,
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
