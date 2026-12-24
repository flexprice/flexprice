package expression

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/domain/events"
)

const (
	peakHours    = `event.timestamp.getHours("Asia/Kolkata") >= 18 || event.timestamp.getHours("Asia/Kolkata") < 5`
	offPeakHours = `event.timestamp.getHours("Asia/Kolkata") >= 5 && event.timestamp.getHours("Asia/Kolkata") < 18`
	afterHalfSix = `event.timestamp.getHours("Asia/Kolkata") * 60 + event.timestamp.getMinutes("Asia/Kolkata") >= 18 * 60 + 30`
)

func TestCELEvaluator_EvaluateFilter(t *testing.T) {
	const noon = "2026-12-24T12:00:00Z"
	tests := []struct {
		name       string
		expr       string
		timestamp  string
		properties map[string]any
		want       bool
	}{
		{name: "just before the first hour", expr: peakHours, timestamp: "2026-12-24T17:59:59.999+05:30", want: false},
		{name: "first hour", expr: peakHours, timestamp: "2026-12-24T18:00:00+05:30", want: true},
		{name: "past midnight", expr: peakHours, timestamp: "2026-12-25T04:59:59+05:30", want: true},
		{name: "after the last hour", expr: peakHours, timestamp: "2026-12-25T05:00:00+05:30", want: false},
		{name: "minute before half past", expr: afterHalfSix, timestamp: "2026-12-24T18:29:59+05:30", want: false},
		{name: "half past", expr: afterHalfSix, timestamp: "2026-12-24T18:30:00+05:30", want: true},
		{name: "hour without a timezone is UTC", expr: `event.timestamp.getHours() == 13`, timestamp: "2026-12-24T18:30:00+05:30", want: true},
		{name: "hour follows daylight saving in summer", expr: `event.timestamp.getHours("America/New_York") == 9`, timestamp: "2026-07-01T13:00:00Z", want: true},
		{name: "hour follows daylight saving in winter", expr: `event.timestamp.getHours("America/New_York") == 9`, timestamp: "2026-12-01T13:00:00Z", want: false},
		{name: "weekday is the local one", expr: `event.timestamp.getDayOfWeek("Asia/Kolkata") in [0, 6]`, timestamp: "2026-12-25T19:00:00Z", want: true},
		{name: "date is the local one", expr: `event.timestamp.getDate("Asia/Kolkata") == 25`, timestamp: "2026-12-24T18:30:00Z", want: true},
		{name: "hour and properties", expr: `(` + peakHours + `) && region == "south" && minutes > 5`, timestamp: "2026-12-24T20:00:00+05:30", properties: map[string]any{"region": "south", "minutes": 6.0}, want: true},
		{name: "hour matches but a property does not", expr: `(` + peakHours + `) && region == "south"`, timestamp: "2026-12-24T20:00:00+05:30", properties: map[string]any{"region": "north"}, want: false},
		{name: "whole number equals a JSON number", expr: `minutes == 6`, timestamp: noon, properties: map[string]any{"minutes": 6.0}, want: true},
		{name: "arithmetic on a property", expr: `minutes * 60 + 30 > 300`, timestamp: noon, properties: map[string]any{"minutes": 6.5}, want: true},
		{name: "arithmetic on a property read by key", expr: `event.properties["bytes"] / 1024 / 1024 >= 1.5`, timestamp: noon, properties: map[string]any{"bytes": 1572864.0}, want: true},
		{name: "number sent as text", expr: `double(minutes) * 60 == 390`, timestamp: noon, properties: map[string]any{"minutes": "6.5"}, want: true},
		{name: "whole number arithmetic", expr: `int(minutes) % 2 == 0 && size(tags) == 2`, timestamp: noon, properties: map[string]any{"minutes": 6.0, "tags": []any{"a", "b"}}, want: true},
		{name: "hour against a property", expr: `event.timestamp.getHours() * 60 >= cutoff`, timestamp: noon, properties: map[string]any{"cutoff": 720.0}, want: true},
		{name: "missing property is not equal", expr: `region == "south"`, timestamp: noon, want: false},
		{name: "missing property is different", expr: `region != "south"`, timestamp: noon, want: true},
		{name: "missing property is null", expr: `region == null`, timestamp: noon, want: true},
		{name: "property name that is not an identifier", expr: `event.properties["call-type"] == "inbound"`, timestamp: noon, properties: map[string]any{"call-type": "inbound"}, want: true},
		{name: "property named event", expr: `event.properties["event"] == "start"`, timestamp: noon, properties: map[string]any{"event": "start"}, want: true},
		{name: "source", expr: `event.source == "api"`, timestamp: noon, want: true},
		{name: "customer", expr: `event.external_customer_id.startsWith("acme-")`, timestamp: noon, want: true},
		{name: "met side of an or hides an error on the other", expr: `event.source == "api" || minutes > 5`, timestamp: noon, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timestamp, err := time.Parse(time.RFC3339, tt.timestamp)
			require.NoError(t, err)

			got, err := NewCELEvaluator().EvaluateFilter(tt.expr, &events.Event{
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

func TestCELEvaluator_EvaluateFilter_PropertyIsNotANumber(t *testing.T) {
	for name, properties := range map[string]map[string]any{
		"missing": nil,
		"text":    {"minutes": "6"},
	} {
		t.Run(name, func(t *testing.T) {
			counted, err := NewCELEvaluator().EvaluateFilter(`minutes > 5`, &events.Event{Properties: properties})
			require.ErrorContains(t, err, "a property is missing or is not the type the expression needs")
			require.False(t, counted)
		})
	}
}

func TestCELEvaluator_EvaluateFilter_EveryMinuteIsPeakOrOffPeak(t *testing.T) {
	midnight := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	for minute := range 24 * 60 {
		event := &events.Event{Timestamp: midnight.Add(time.Duration(minute) * time.Minute)}
		peak, err := NewCELEvaluator().EvaluateFilter(peakHours, event)
		require.NoError(t, err)
		offPeak, err := NewCELEvaluator().EvaluateFilter(offPeakHours, event)
		require.NoError(t, err)
		require.NotEqual(t, peak, offPeak, event.Timestamp)
	}
}

func TestCELEvaluator_ValidateFilter(t *testing.T) {
	tests := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{name: "hours", expr: peakHours},
		{name: "offset instead of a timezone", expr: `event.timestamp.getHours("+05:30") >= 18`},
		{name: "empty", expr: "", wantErr: "empty"},
		{name: "syntax", expr: `region ==`, wantErr: "syntax error at line 1, character 10"},
		{name: "number", expr: `event.timestamp.getHours("Asia/Kolkata")`, wantErr: "must be true or false"},
		{name: "misspelled event field", expr: `event.timstamp.getHours("Asia/Kolkata") > 5`, wantErr: "event has no field timstamp"},
		{name: "misspelled function", expr: `event.timestamp.getHour("Asia/Kolkata") > 5`, wantErr: "undeclared reference to 'getHour' at line 1, character 24"},
		{name: "misspelled timezone", expr: `event.source == "api" || event.timestamp.getHours("Asia/Kolkatta") > 5`, wantErr: "unknown timezone: Asia/Kolkatta"},
		{name: "half past written as a fraction of an hour", expr: `event.timestamp.getHours("Asia/Kolkata") >= 18.5`, wantErr: "no matching overload"},
		{name: "minutes added to an hour", expr: `event.timestamp.getHours() * 60 + minutes > 5`, wantErr: "no matching overload"},
		{name: "text compared with a number", expr: `event.source > 5`, wantErr: "no matching overload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NewCELEvaluator().ValidateFilter(tt.expr)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// A quantity divides 5 / 2 into 2.5 and a filter into 2, so the same text must not share a cached program.
func TestCELEvaluator_FilterAndQuantityOfTheSameText(t *testing.T) {
	const expr = `tokens > 5 / 2`
	evaluator := NewCELEvaluator()
	event := &events.Event{Properties: map[string]any{"tokens": 2.25}}

	_, err := evaluator.EvaluateQuantity(expr, event.Properties)
	require.ErrorContains(t, err, "must evaluate to a number")

	counted, err := evaluator.EvaluateFilter(expr, event)
	require.NoError(t, err)
	require.True(t, counted)
}
