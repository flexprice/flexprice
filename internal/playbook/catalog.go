package playbook

import (
	"strings"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// CatalogAction is the workflow catalog action the step runs, or "" for an unknown step action.
func (s Step) CatalogAction() string {
	return actions.DunningActionByStepAction[s.Action]
}

// catalogInput is the step as its catalog action's input, or nil for an unknown step action.
func (s Step) catalogInput() actions.Input {
	switch s.Action {
	case types.PlaybookStepActionSendEmail:
		return &actions.SendDunningEmailInput{
			Tone:         s.Tone,
			TemplateID:   lo.FromPtr(s.TemplateID),
			SenderID:     lo.FromPtr(s.SenderID),
			ThreadMode:   s.ThreadMode,
			ApprovalMode: s.ApprovalMode,
		}
	case types.PlaybookStepActionPauseServices:
		return &actions.PauseServicesInput{ApprovalMode: s.ApprovalMode}
	}
	return nil
}

// validateCatalogInput checks the step's fields with its catalog action's input, reporting them under the step.
func validateCatalogInput(s Step, path string, add func(string, string)) {
	in := s.catalogInput()
	if in == nil {
		return
	}
	err := in.Validate()
	if err == nil {
		return
	}
	var fieldErrors ierr.FieldErrors
	if !ierr.As(err, &fieldErrors) {
		add(path, "is invalid.")
		return
	}
	for _, fe := range fieldErrors {
		add(path+"."+fe.Path, strings.TrimPrefix(fe.Message, fe.Path+" "))
	}
}
