package workflowdef

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	refKey = "$ref"

	// maxGroupDepth is how deep groups of values can nest.
	maxGroupDepth = 2
)

// Value is a step input: a fixed value, a reference, or a group of values.
type Value struct {
	Ref    string
	Fixed  any
	Fields map[string]Value

	// parseError says what is wrong with a malformed reference or group; Validate reports it at the value's path.
	parseError string
}

// IsRef reports whether the value is a reference.
func (v Value) IsRef() bool {
	return v.Ref != ""
}

// IsGroup reports whether the value is a group of values.
func (v Value) IsGroup() bool {
	return v.Fields != nil
}

func (v *Value) UnmarshalJSON(data []byte) error {
	return v.decode(data, 0)
}

// decode reads a value nested depth groups deep.
func (v *Value) decode(data []byte, depth int) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var fixed any
		if err := dec.Decode(&fixed); err != nil {
			return err
		}
		*v = Value{Fixed: fixed}
		return nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}

	rawRef, isRef := obj[refKey]
	if !isRef {
		if depth >= maxGroupDepth {
			*v = Value{parseError: fmt.Sprintf("nests objects more than %d deep.", maxGroupDepth)}
			return nil
		}

		fields := make(map[string]Value, len(obj))
		for name, raw := range obj {
			var field Value
			if err := field.decode(raw, depth+1); err != nil {
				return err
			}
			fields[name] = field
		}
		*v = Value{Fields: fields}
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

	*v = Value{Ref: ref}
	return nil
}

func (v Value) MarshalJSON() ([]byte, error) {
	if v.IsRef() {
		return json.Marshal(map[string]any{refKey: v.Ref})
	}

	if v.IsGroup() {
		return json.Marshal(v.Fields)
	}

	return json.Marshal(v.Fixed)
}
