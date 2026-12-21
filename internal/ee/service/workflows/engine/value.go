package engine

import (
	"bytes"
	"encoding/json"
)

const refKey = "$ref"

// ValueType says where a step input's value comes from.
type ValueType string

const (
	// ValueTypeFixed is a value used as written.
	ValueTypeFixed ValueType = "fixed"
	// ValueTypeRef is a reference, read when the step runs.
	ValueTypeRef ValueType = "ref"
)

// Value is one step input. In JSON a reference is {"$ref": "..."}; any other non-object is a fixed value.
type Value struct {
	Type ValueType
	// Value is the fixed value, or the reference string when Type is ref.
	Value any

	// parseError says what is wrong with a malformed value; Validate reports it at the value's path.
	parseError string
}

// Ref returns the reference string of a ref value.
func (v Value) Ref() string {
	ref, _ := v.Value.(string)
	return ref
}

func (v *Value) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var fixed any
		if err := dec.Decode(&fixed); err != nil {
			return err
		}
		*v = Value{Type: ValueTypeFixed, Value: fixed}
		return nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}

	rawRef, isRef := obj[refKey]
	if !isRef {
		*v = Value{parseError: "must be a single value or a $ref reference, not an object."}
		return nil
	}

	if len(obj) > 1 {
		*v = Value{parseError: "is a reference, so it can only have a $ref key."}
		return nil
	}

	var ref string
	if err := json.Unmarshal(rawRef, &ref); err != nil || ref == "" {
		*v = Value{parseError: "has a $ref that is not a reference string."}
		return nil
	}

	*v = Value{Type: ValueTypeRef, Value: ref}
	return nil
}

func (v Value) MarshalJSON() ([]byte, error) {
	if v.Type == ValueTypeRef {
		return json.Marshal(map[string]any{refKey: v.Ref()})
	}

	return json.Marshal(v.Value)
}
