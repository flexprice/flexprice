package flow

import (
	"bytes"
	"encoding/json"
	"errors"
)

const (
	refKey = "$ref"
	orKey  = "$or"
)

// Value is a step input: a fixed value, a reference with an optional $or fallback, or a group of values.
type Value struct {
	Ref    string
	Or     *Value
	Fixed  any
	Fields map[string]Value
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
			return errors.New("a $or needs a $ref next to it")
		}
		fields := make(map[string]Value, len(obj))
		for name, raw := range obj {
			var field Value
			if err := json.Unmarshal(raw, &field); err != nil {
				return err
			}
			fields[name] = field
		}
		*v = Value{Fields: fields}
		return nil
	}

	for name := range obj {
		if name != refKey && name != orKey {
			return errors.New("a reference can only have $ref and $or keys")
		}
	}

	var ref string
	if err := json.Unmarshal(rawRef, &ref); err != nil || ref == "" {
		return errors.New("$ref must be a reference string")
	}
	out := Value{Ref: ref}

	if rawOr, ok := obj[orKey]; ok {
		var or Value
		if err := json.Unmarshal(rawOr, &or); err != nil {
			return err
		}
		if or.Or != nil {
			return errors.New("a $or can't hold another $or")
		}
		if or.IsGroup() {
			return errors.New("a $or holds a reference or a single value")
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
