package automation

import (
	"encoding/json"
	"strings"
)

// FieldType is the type of a resource field.
type FieldType string

const (
	FieldString FieldType = "string"
	FieldEnum   FieldType = "enum"
	FieldNumber FieldType = "number"
	FieldMoney  FieldType = "money"
	FieldTime   FieldType = "time"
	FieldBool   FieldType = "bool"
)

// FieldSpec describes one field a condition or template can use.
type FieldSpec struct {
	Path    string    `json:"path"`
	Label   string    `json:"label"`
	Type    FieldType `json:"type"`
	Options []string  `json:"options,omitempty"`
}

// ResourceSpec is a resource type Playbooks can select: its fields, including fields of related records
// reached through a declared relation (for example invoice.customer.*). MetadataPrefixes are paths under
// which any key is a string field, such as "invoice.metadata.".
type ResourceSpec struct {
	Name             string      `json:"name"`
	Label            string      `json:"label"`
	Fields           []FieldSpec `json:"fields"`
	MetadataPrefixes []string    `json:"metadata_prefixes"`
	Events           []string    `json:"events"`
}

// Field returns the spec for path, accepting metadata keys under a declared prefix.
func (r ResourceSpec) Field(path string) (FieldSpec, bool) {
	for _, f := range r.Fields {
		if f.Path == path {
			return f, true
		}
	}
	for _, p := range r.MetadataPrefixes {
		if strings.HasPrefix(path, p) && len(path) > len(p) && !strings.Contains(path[len(p):], ".") {
			return FieldSpec{Path: path, Label: path, Type: FieldString}, true
		}
	}
	return FieldSpec{}, false
}

// InputSpec describes one action input.
type InputSpec struct {
	Name     string    `json:"name"`
	Label    string    `json:"label"`
	Type     FieldType `json:"type"`
	Required bool      `json:"required"`
	Options  []string  `json:"options,omitempty"`
	// Template inputs may contain {{field}} references.
	Template bool `json:"template"`
}

// ActionSpec is an entry in the action catalogue.
type ActionSpec struct {
	Name        string      `json:"name"`
	Label       string      `json:"label"`
	Description string      `json:"description"`
	Resources   []string    `json:"resources"`
	Inputs      []InputSpec `json:"inputs"`
	// SupportsReview actions honour the step's review policy and the tenant's controls.
	SupportsReview bool `json:"supports_review"`
	// Repeating effects may happen again in a later business cycle (one per day); one-off effects happen once
	// per target.
	Repeating bool `json:"repeating"`
}

// SupportsResource reports whether the action can act on records of resource.
func (a ActionSpec) SupportsResource(resource string) bool {
	for _, r := range a.Resources {
		if r == resource {
			return true
		}
	}
	return false
}

// Catalog is what validation needs to know about registered resources and actions.
type Catalog interface {
	Resource(name string) (ResourceSpec, bool)
	Action(name string) (ActionSpec, bool)
	// ActionAvailable explains why an action cannot run in this deployment or environment, or returns "".
	ActionAvailable(name string) string
}

// StaticCatalog is a Catalog over fixed specs, with an optional availability check.
type StaticCatalog struct {
	Resources   map[string]ResourceSpec
	Actions     map[string]ActionSpec
	Unavailable map[string]string
}

func (c StaticCatalog) Resource(name string) (ResourceSpec, bool) {
	r, ok := c.Resources[name]
	return r, ok
}

func (c StaticCatalog) Action(name string) (ActionSpec, bool) {
	a, ok := c.Actions[name]
	return a, ok
}

func (c StaticCatalog) ActionAvailable(name string) string {
	return c.Unavailable[name]
}

// InputString reads a string input, or "" when it is missing or not a string.
func InputString(inputs map[string]json.RawMessage, name string) string {
	raw, ok := inputs[name]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}
