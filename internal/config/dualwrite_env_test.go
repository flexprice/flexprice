package config

import "testing"

// TestKafkaSecondaryAbsentByDefault confirms single-cluster is the default (no dual-write).
func TestKafkaSecondaryAbsentByDefault(t *testing.T) {
	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig failed: %v", err)
	}
	if cfg.KafkaSecondary != nil {
		t.Errorf("expected KafkaSecondary nil by default (single-cluster), got %+v", cfg.KafkaSecondary)
	}
}
