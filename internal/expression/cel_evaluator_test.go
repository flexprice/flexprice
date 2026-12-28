package expression

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCELEvaluator_EvaluateQuantity(t *testing.T) {
	eval := NewCELEvaluator()

	tests := []struct {
		name       string
		expr       string
		properties map[string]interface{}
		want       decimal.Decimal
		wantErr    bool
	}{
		{
			name:       "product of fields",
			expr:       "token * duration * pixel",
			properties: map[string]interface{}{"token": 10, "duration": 3, "pixel": 100},
			want:       decimal.NewFromInt(3000),
		},
		{
			name:       "division",
			expr:       "double(duration_ms) / 1000.0",
			properties: map[string]interface{}{"duration_ms": 5000},
			want:       decimal.NewFromFloat(5),
		},
		{
			// Headline behavior: integer-literal division is real, not truncated.
			name:       "real division with integer literal",
			expr:       "total / 4",
			properties: map[string]interface{}{"total": 10},
			want:       decimal.NewFromFloat(2.5),
		},
		{
			name:       "missing key defaults to 0",
			expr:       "a + b",
			properties: map[string]interface{}{"a": 10},
			want:       decimal.NewFromInt(10),
		},
		{
			name:       "numeric string coerced to number",
			expr:       "tokens * 3",
			properties: map[string]interface{}{"tokens": "2"},
			want:       decimal.NewFromInt(6),
		},
		{
			name:       "fractional string coerced to float",
			expr:       "amount * 1.0",
			properties: map[string]interface{}{"amount": "5.5"},
			want:       decimal.NewFromFloat(5.5),
		},
		{
			name:       "non-numeric string used in math errors",
			expr:       "a * b",
			properties: map[string]interface{}{"a": 2, "b": "abc"},
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := eval.EvaluateQuantity(tt.expr, tt.properties)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.True(t, tt.want.Equal(got), "expected %s, got %s", tt.want.String(), got.String())
		})
	}
}

func TestCELEvaluator_Cache(t *testing.T) {
	eval := NewCELEvaluator()

	// First call compiles
	got1, err := eval.EvaluateQuantity("a + b", map[string]interface{}{"a": 1, "b": 2})
	require.NoError(t, err)
	assert.True(t, decimal.NewFromInt(3).Equal(got1))

	// Second call uses cache
	got2, err := eval.EvaluateQuantity("a + b", map[string]interface{}{"a": 5, "b": 2})
	require.NoError(t, err)
	assert.True(t, decimal.NewFromInt(7).Equal(got2))
}

func TestCELEvaluator_DivideByZero(t *testing.T) {
	eval := NewCELEvaluator()

	// All arithmetic is double, so dividing by zero yields +Inf rather than a CEL
	// error. The non-finite guard in toDecimal must turn that into a clean error
	// instead of panicking decimal.NewFromFloat.
	cases := []struct {
		name       string
		expr       string
		properties map[string]interface{}
	}{
		{"missing divisor", "a / b", map[string]interface{}{"a": 10}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, err := eval.EvaluateQuantity(tc.expr, tc.properties)
				require.Error(t, err)
			})
		})
	}
}

func TestCELEvaluator_Validate(t *testing.T) {
	eval := NewCELEvaluator()

	t.Run("valid expression", func(t *testing.T) {
		require.NoError(t, eval.Validate("tokens * 2 + overage"))
	})
	t.Run("syntax error", func(t *testing.T) {
		require.Error(t, eval.Validate("a + "))
	})
	t.Run("no variable identifiers", func(t *testing.T) {
		require.Error(t, eval.Validate("1 + 2"))
	})
	t.Run("non-numeric expression rejected at definition time", func(t *testing.T) {
		// Modulo has no double overload; the fully-typed env rejects it on compile
		// rather than letting it fail per-event at runtime.
		require.Error(t, eval.Validate("a % b"))
	})
}

func TestCELEvaluator_MathFunctions(t *testing.T) {
	eval := NewCELEvaluator()

	tests := []struct {
		name       string
		expr       string
		properties map[string]interface{}
		want       decimal.Decimal
		wantErr    bool
	}{
		{name: "max picks larger field", expr: "max(api_calls, floor_value)", properties: map[string]interface{}{"api_calls": 7, "floor_value": 10}, want: decimal.NewFromInt(10)},

		{name: "min vs quota", expr: "min(usage, quota)", properties: map[string]interface{}{"usage": 120, "quota": 100}, want: decimal.NewFromInt(100)},

		// abs
		{name: "abs of negative", expr: "abs(x)", properties: map[string]interface{}{"x": -7.5}, want: decimal.NewFromFloat(7.5)},

		// ceil / floor / round
		{name: "ceil rounds up", expr: "ceil(seconds / 60)", properties: map[string]interface{}{"seconds": 61}, want: decimal.NewFromInt(2)},
		{name: "floor truncates", expr: "floor(x)", properties: map[string]interface{}{"x": 2.9}, want: decimal.NewFromInt(2)},
		{name: "round half away from zero positive", expr: "round(x)", properties: map[string]interface{}{"x": 0.5}, want: decimal.NewFromInt(1)},

		// pow / sqrt / log
		{name: "pow integer", expr: "pow(base, 10)", properties: map[string]interface{}{"base": 2}, want: decimal.NewFromInt(1024)},
		{name: "sqrt of four", expr: "sqrt(x)", properties: map[string]interface{}{"x": 4}, want: decimal.NewFromInt(2)},
		{name: "log of one is zero", expr: "log(x)", properties: map[string]interface{}{"x": 1}, want: decimal.Zero},

		// Composition: nested + arithmetic
		{name: "compose floor + min + multiplication", expr: "floor(min(a, b) * c)", properties: map[string]interface{}{"a": 5.7, "b": 6.0, "c": 1.5}, want: decimal.NewFromInt(8)},

		// Error: non-finite results caught by toDecimal guard
		{name: "sqrt of negative is NaN", expr: "sqrt(x)", properties: map[string]interface{}{"x": -1}, wantErr: true},

		{name: "full pulse: zero pulse", expr: "duration <= 10 ? 0 : ceil(duration / 15) * 15", properties: map[string]interface{}{"duration": 8}, want: decimal.NewFromInt(0)},
		{name: "full pulse: usage greater than pulse", expr: "duration <= 10 ? 0 : ceil(duration / 15) * 15", properties: map[string]interface{}{"duration": 18}, want: decimal.NewFromInt(30)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := eval.EvaluateQuantity(tt.expr, tt.properties)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.True(t, tt.want.Equal(got), "expected %s, got %s", tt.want.String(), got.String())
		})
	}
}

func TestCELEvaluator_MathFunctions_Validate(t *testing.T) {
	eval := NewCELEvaluator()

	t.Run("unknown function rejected", func(t *testing.T) {
		// Sanity-check that we didn't accidentally register everything in math.
		require.Error(t, eval.Validate("tan(theta)"))
	})
}

func TestCELEvaluator_RejectsNonFiniteProperties(t *testing.T) {
	eval := NewCELEvaluator()

	cases := []struct {
		name string
		val  any
	}{
		{"float64 NaN", math.NaN()},
		{"json.Number Inf", json.Number("Inf")},
		{"string Inf", "Inf"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := eval.EvaluateQuantity("a + 1", map[string]interface{}{"a": c.val})
			require.Error(t, err, "non-finite property must be rejected at the boundary")
		})
	}
}

func TestCELEvaluator_NonNumericErrorOmitsRawValue(t *testing.T) {
	eval := NewCELEvaluator()

	// A property value that doubles as a PII proxy. The error must not echo it.
	const piiValue = "secret@example.com"
	_, err := eval.EvaluateQuantity("a * 2", map[string]interface{}{"a": piiValue})
	require.Error(t, err)
	if strings.Contains(err.Error(), piiValue) {
		t.Fatalf("error message leaks raw property value: %v", err)
	}
	// Type info is allowed (and helpful for debugging) — confirm the message
	// still identifies the property by name so operators can act on it.
	if !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("error message should name the property: %v", err)
	}
}

func TestCELEvaluator_Identifiers(t *testing.T) {
	ids, err := NewCELEvaluator().Identifiers("max(input_tokens, 1) * 2 + output_tokens")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"input_tokens", "output_tokens"}, ids)

	_, err = NewCELEvaluator().Identifiers("input_tokens +")
	assert.Error(t, err)
}

func TestCELEvaluator_ValidateLimits(t *testing.T) {
	eval := NewCELEvaluator()

	long := "a" + strings.Repeat(" + a", MaxExpressionLength/4+1)
	require.Greater(t, len(long), MaxExpressionLength)
	err := eval.Validate(long)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "maximum length")

	ids := make([]string, MaxExpressionIdents+1)
	for i := range ids {
		ids[i] = "v" + strings.Repeat("x", i%3) + string(rune('a'+i/26)) + string(rune('a'+i%26))
	}
	err = eval.Validate(strings.Join(ids, " + "))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "distinct identifiers")

	require.NoError(t, eval.Validate("input_tokens * 2 + max(output_tokens, 1)"))
	got, err := eval.EvaluateQuantity("input_tokens * 2", map[string]interface{}{"input_tokens": 3})
	require.NoError(t, err)
	assert.True(t, got.Equal(decimal.NewFromInt(6)))
}

func TestCELEvaluator_CacheBounded(t *testing.T) {
	eval := &CELEvaluator{parser: NewCELEvaluator().parser}
	for i := 0; i < maxCachedPrograms+5; i++ {
		_, err := eval.EvaluateQuantity("a + "+strconv.Itoa(i), map[string]interface{}{"a": 1})
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, eval.cacheSize.Load(), int64(maxCachedPrograms))
}
