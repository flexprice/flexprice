package kafka

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
)

func TestNewProducerRejectsInvalidCompression(t *testing.T) {
	cfg := &config.Configuration{Kafka: config.KafkaConfig{Compression: "brotli"}}
	if _, err := NewProducer(cfg); err == nil {
		t.Fatal("NewProducer() error = nil, want error for invalid compression")
	}
}
