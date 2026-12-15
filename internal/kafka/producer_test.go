package kafka

import (
	"testing"

	"github.com/Shopify/sarama"
)

func TestParseCompression(t *testing.T) {
	cases := []struct {
		in      string
		want    sarama.CompressionCodec
		wantErr bool
	}{
		{"", sarama.CompressionNone, false},
		{"none", sarama.CompressionNone, false},
		{"gzip", sarama.CompressionGZIP, false},
		{"snappy", sarama.CompressionSnappy, false},
		{"lz4", sarama.CompressionLZ4, false},
		{"zstd", sarama.CompressionZSTD, false},
		{"ZSTD", sarama.CompressionZSTD, false},
		{"brotli", sarama.CompressionNone, true},
	}
	for _, c := range cases {
		got, err := ParseCompression(c.in)
		if (err != nil) != c.wantErr {
			t.Fatalf("%q: err = %v, wantErr %v", c.in, err, c.wantErr)
		}
		if got != c.want {
			t.Errorf("%q: got %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseRequiredAcks(t *testing.T) {
	cases := []struct {
		in      string
		want    sarama.RequiredAcks
		wantErr bool
	}{
		{"", sarama.WaitForLocal, false},
		{"local", sarama.WaitForLocal, false},
		{"1", sarama.WaitForLocal, false},
		{"all", sarama.WaitForAll, false},
		{"ALL", sarama.WaitForAll, false},
		{"-1", sarama.WaitForAll, false},
		{"none", sarama.WaitForLocal, true},
	}
	for _, c := range cases {
		got, err := ParseRequiredAcks(c.in)
		if (err != nil) != c.wantErr {
			t.Fatalf("%q: err = %v, wantErr %v", c.in, err, c.wantErr)
		}
		if got != c.want {
			t.Errorf("%q: got %v, want %v", c.in, got, c.want)
		}
	}
}
