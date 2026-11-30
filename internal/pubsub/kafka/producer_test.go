package kafka

import (
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
)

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
