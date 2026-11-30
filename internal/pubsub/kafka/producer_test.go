package kafka

import (
	"strings"
	"testing"

	"github.com/Shopify/sarama"
	"github.com/flexprice/flexprice/internal/config"
)

func TestProducerSaramaConfigCompression(t *testing.T) {
	for in, want := range map[string]sarama.CompressionCodec{
		"":     sarama.CompressionNone,
		"gzip": sarama.CompressionGZIP,
		"zstd": sarama.CompressionZSTD,
	} {
		cfg := &config.Configuration{Kafka: config.KafkaConfig{Compression: in}}
		sc, err := producerSaramaConfig(cfg)
		if err != nil {
			t.Fatalf("producerSaramaConfig(%q) error = %v", in, err)
		}
		if sc.Producer.Compression != want {
			t.Errorf("producerSaramaConfig(%q) compression = %v, want %v", in, sc.Producer.Compression, want)
		}
	}
}

func TestNewProducerRejectsInvalidCompression(t *testing.T) {
	cfg := &config.Configuration{Kafka: config.KafkaConfig{
		Brokers:     []string{"localhost:9092"},
		Compression: "brotli",
	}}
	_, err := NewProducer(cfg)
	if err == nil || !strings.Contains(err.Error(), "invalid kafka compression") {
		t.Fatalf("NewProducer() error = %v, want invalid kafka compression", err)
	}
}
