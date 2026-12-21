package actions

import (
	"github.com/flexprice/flexprice/internal/types"
)

func customerActions() []*Action {
	return []*Action{
		{
			Name:         "find_or_create_customer",
			Version:      1,
			Kind:         types.WorkflowActionKindAction,
			Category:     types.WorkflowActionCategoryCustomer,
			Title:        "Find or create customer",
			Description:  "Finds the customer by external id, or creates it.",
			ActivityName: "FindOrCreateCustomerActivity",
			StartToClose: defaultStartToClose,
			Retry:        defaultRetry,
			Entities:     []types.Entity{types.EntityCustomer},
			input:        func() any { return &FindOrCreateCustomerInput{} },
			output:       func() any { return &FindOrCreateCustomerOutput{} },
		},
	}
}

type FindOrCreateCustomerInput struct {
	ExternalID string `json:"external_id" validate:"required" jsonschema:"title=External customer id"`
	Name       string `json:"name,omitempty" jsonschema:"title=Name,description=Defaults to the external id"`
	Email      string `json:"email,omitempty" validate:"omitempty,email" jsonschema:"title=Email,format=email"`
}

func (in *FindOrCreateCustomerInput) Validate() error {
	return validateStruct(in).Err()
}

type FindOrCreateCustomerOutput struct {
	CustomerID string `json:"customer_id" jsonschema:"title=Customer id"`
}
