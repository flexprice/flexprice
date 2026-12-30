package expression

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/domain/events"
)

func TestEventFilterEvaluator_Evaluate(t *testing.T) {
	const (
		noon = "2026-12-24T12:00:00Z"
		peak = `event.hour >= 18 || event.hour < 5`
		// 18:00 to 05:00 in India is 12:30 to 23:30 in UTC.
		indiaNight = `event.hour * 60 + event.minute >= 750 && event.hour * 60 + event.minute < 1410`
	)
	tests := []struct {
		name       string
		expr       string
		timestamp  string
		properties map[string]any
		want       bool
	}{
		{name: "just before the first hour", expr: peak, timestamp: "2026-12-24T17:59:59.999Z", want: false},
		{name: "first hour", expr: peak, timestamp: "2026-12-24T18:00:00Z", want: true},
		{name: "past midnight", expr: peak, timestamp: "2026-12-25T04:59:59Z", want: true},
		{name: "after the last hour", expr: peak, timestamp: "2026-12-25T05:00:00Z", want: false},
		{name: "just before a half hour", expr: indiaNight, timestamp: "2026-12-24T17:59:59+05:30", want: false},
		{name: "from a half hour", expr: indiaNight, timestamp: "2026-12-24T18:00:00+05:30", want: true},
		{name: "just before the last half hour", expr: indiaNight, timestamp: "2026-12-25T04:59:59+05:30", want: true},
		{name: "after the last half hour", expr: indiaNight, timestamp: "2026-12-25T05:00:00+05:30", want: false},
		{name: "before a planned date", expr: `event.timestamp < timestamp("2026-12-24T17:30:00+05:30")`, timestamp: noon, want: false},
		{name: "hour and property", expr: `(` + peak + `) && event.property("region") == "south"`, timestamp: "2026-12-24T20:00:00Z", properties: map[string]any{"region": "south"}, want: true},
		{name: "hour matches but the property does not", expr: `(` + peak + `) && event.property("region") == "south"`, timestamp: "2026-12-24T20:00:00Z", properties: map[string]any{"region": "north"}, want: false},
		{name: "property name with a dash", expr: `event.property("call-type") == "inbound"`, timestamp: noon, properties: map[string]any{"call-type": "inbound"}, want: true},
		{name: "number", expr: `event.property("minutes") > 5 && event.property("minutes") != 6`, timestamp: noon, properties: map[string]any{"minutes": 6.5}, want: true},
		{name: "whole number", expr: `event.property("status") == 200 && event.property("status") in [200, 201]`, timestamp: noon, properties: map[string]any{"status": 200.0}, want: true},
		{name: "true or false", expr: `event.property("paid") == true`, timestamp: noon, properties: map[string]any{"paid": true}, want: true},
		{name: "nested value", expr: `event.property("user").tier == "gold"`, timestamp: noon, properties: map[string]any{"user": map[string]any{"tier": "gold"}}, want: true},
		{name: "number arithmetic", expr: `event.property("seconds") / 60.0 > 5.0`, timestamp: noon, properties: map[string]any{"seconds": 330.0}, want: true},
		{name: "number sent as text", expr: `double(event.property("minutes")) > 5.0`, timestamp: noon, properties: map[string]any{"minutes": "6.5"}, want: true},
		{name: "list", expr: `"b" in event.property("tags")`, timestamp: noon, properties: map[string]any{"tags": []any{"a", "b"}}, want: true},
		{name: "missing property is not equal", expr: `event.property("region") == "south"`, timestamp: noon, want: false},
		{name: "missing property is different", expr: `event.property("region") != "south"`, timestamp: noon, want: true},
		{name: "source and customer", expr: `event.source == "api" && event.external_customer_id.startsWith("acme-")`, timestamp: noon, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timestamp, err := time.Parse(time.RFC3339, tt.timestamp)
			require.NoError(t, err)

			got, err := NewEventFilterEvaluator().Evaluate(tt.expr, &events.Event{
				Source:             "api",
				ExternalCustomerID: "acme-1",
				Timestamp:          timestamp,
				Properties:         tt.properties,
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestEventFilterEvaluator_Evaluate_WrongPropertyType(t *testing.T) {
	tests := []struct {
		name       string
		expr       string
		properties map[string]any
	}{
		{name: "missing", expr: `event.property("minutes") > 5`},
		{name: "text", expr: `event.property("minutes") > 5`, properties: map[string]any{"minutes": "6"}},
		{name: "whole number arithmetic", expr: `event.property("minutes") * 60 > 300`, properties: map[string]any{"minutes": 6.0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counted, err := NewEventFilterEvaluator().Evaluate(tt.expr, &events.Event{Properties: tt.properties})
			require.ErrorContains(t, err, "no such overload")
			require.False(t, counted)
		})
	}
}

func TestEventFilterEvaluator_Validate(t *testing.T) {
	tests := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{name: "hours", expr: `event.hour >= 18 || event.hour < 5`},
		{name: "syntax", expr: `event.hour >`, wantErr: "Syntax error"},
		{name: "number", expr: `event.hour`, wantErr: "must be true or false, got int"},
		{name: "misspelled field", expr: `event.huor > 5`, wantErr: "undefined field 'huor' at character 6"},
		{name: "property without event.property", expr: `region == "south"`, wantErr: "undeclared reference to 'region'"},
		{name: "half past written as a fraction of an hour", expr: `event.hour >= 12.5`, wantErr: "no matching overload"},
		{name: "text compared with a number", expr: `event.source > 5`, wantErr: "no matching overload"},
		{name: "too long", expr: strings.Repeat(" ", MaxExpressionLength) + `true`, wantErr: "maximum length"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NewEventFilterEvaluator().Validate(tt.expr)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
