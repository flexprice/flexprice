package workflowdef

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	refKey = "$ref"
	orKey  = "$or"

	// maxGroupDepth is how deep groups of values can nest.
	maxGroupDepth = 2
)

// Value is a step input: a fixed value, a reference with an optional $or fallback, or a group of values.
type Value struct {
	Ref    string
	Or     *Value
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
		if _, ok := obj[orKey]; ok {
			*v = Value{parseError: "has a $or without a $ref next to it."}
			return nil
		}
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

	for name := range obj {
		if name != refKey && name != orKey {
			*v = Value{parseError: "is a reference, so it can only have $ref and $or keys."}
			return nil
		}
	}

	var ref string
	if err := json.Unmarshal(rawRef, &ref); err != nil || ref == "" {
		*v = Value{parseError: "has a $ref that is not a reference string."}
		return nil
	}
	out := Value{Ref: ref}

	if rawOr, ok := obj[orKey]; ok {
		// Checked before decoding, so a chain of nested $or is never walked.
		var orObj map[string]json.RawMessage
		if json.Unmarshal(rawOr, &orObj) == nil {
			if _, nested := orObj[orKey]; nested {
				*v = Value{parseError: "has a $or that holds another $or."}
				return nil
			}
		}

		var or Value
		if err := or.decode(rawOr, depth); err != nil {
			return err
		}
		switch {
		case or.parseError != "":
			*v = Value{parseError: or.parseError}
			return nil
		case or.Or != nil:
			*v = Value{parseError: "has a $or that holds another $or."}
			return nil
		case or.IsGroup():
			*v = Value{parseError: "has a $or that is an object; use a reference or a single value."}
			return nil
		}
		out.Or = &or
	}

	*v = out
	return nil
}

func (v Value) MarshalJSON() ([]byte, error) {
	if v.IsRef() {
		obj := map[string]any{refKey: v.Ref}
		if v.Or != nil {
			obj[orKey] = *v.Or
		}
		return json.Marshal(obj)
	}

	if v.IsGroup() {
		return json.Marshal(v.Fields)
	}

	return json.Marshal(v.Fixed)
}
