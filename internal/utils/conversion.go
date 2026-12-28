package utils

import (
	"encoding/json"
	"math"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// ToStruct converts a map[string]interface{} to a typed struct
// Completely stateless - just give it a value and it returns the typed struct
// Uses JSON marshal/unmarshal for better handling of nested structs, slices, and custom types
func ToStruct[T any](value map[string]interface{}) (T, error) {
	var result T

	if value == nil {
		return result, nil
	}

	// Convert map to JSON bytes, then unmarshal directly to struct
	// This leverages Go's built-in JSON unmarshaling which handles:
	// - Nested structs and slices
	// - Custom types with UnmarshalJSON methods (like decimal.Decimal)
	// - Type conversions (string to decimal, etc.)
	jsonBytes, err := json.Marshal(value)
	if err != nil {
		return result, ierr.WithError(err).
			WithHint("Failed to marshal map to JSON").
			Mark(ierr.ErrValidation)
	}

	if err := json.Unmarshal(jsonBytes, &result); err != nil {
		return result, ierr.WithError(err).
			WithHint("Failed to unmarshal JSON to struct").
			Mark(ierr.ErrValidation)
	}

	return result, nil
}

// ToMap converts a typed struct to map[string]interface{}
// Completely stateless - just give it a struct and it returns the map
func ToMap[T any](value T) (map[string]interface{}, error) {
	jsonBytes, err := json.Marshal(value)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to marshal value to JSON").
			Mark(ierr.ErrValidation)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(jsonBytes, &result); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to unmarshal JSON to map").
			Mark(ierr.ErrValidation)
	}

	return result, nil
}

// MapString reads a string value from a string-keyed map, or "" when the key is missing or not a string.
func MapString(m map[string]interface{}, key string) string {
	value, _ := m[key].(string)
	return value
}

// MapInt reads an integer value from a string-keyed map, accepting int, int64, and whole float64
// (as produced by encoding/json unmarshaling into map[string]interface{}).
func MapInt(m map[string]interface{}, key string) (int, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < math.MinInt || n >= float64(math.MaxInt) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}
