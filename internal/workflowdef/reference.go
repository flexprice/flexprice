package workflowdef

import (
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// Ref is a parsed reference: input.<name> or steps.<id>.output.<key>.
type Ref struct {
	Input     string
	StepID    string
	OutputKey string
}

// ParseRef parses a reference string.
func ParseRef(s string) (Ref, error) {
	parts := strings.Split(s, ".")

	if len(parts) == 2 && parts[0] == "input" && parts[1] != "" {
		return Ref{Input: parts[1]}, nil
	}

	if len(parts) == 4 && parts[0] == "steps" && parts[2] == "output" && parts[1] != "" && parts[3] != "" {
		return Ref{StepID: parts[1], OutputKey: parts[3]}, nil
	}

	return Ref{}, ierr.NewErrorf("invalid reference %q", s).
		WithHintf("%s is not a valid reference. Use input.<name> or steps.<id>.output.<key>.", s).
		Mark(ierr.ErrValidation)
}

func (r Ref) String() string {
	if r.Input != "" {
		return "input." + r.Input
	}
	return "steps." + r.StepID + ".output." + r.OutputKey
}
