package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/customerdeletion"
	"github.com/flexprice/flexprice/internal/types"
)

type CreateCustomerDeletionRequest struct {
	RequestedVia types.CustomerDeletionRequestedVia `json:"requested_via,omitempty"`
	Reason       string                             `json:"reason,omitempty"`
}

func (r *CreateCustomerDeletionRequest) Validate() error {
	if r.RequestedVia == "" {
		r.RequestedVia = types.CustomerDeletionRequestedViaAPI
	}
	return r.RequestedVia.Validate()
}

type CustomerDeletionCategoryResponse struct {
	ID          string                             `json:"id"`
	Category    types.CustomerDeletionCategoryType `json:"category"`
	Disposition types.CustomerDeletionDisposition  `json:"disposition"`
	LegalBasis  string                             `json:"legal_basis,omitempty"`
	VerifiedAt  *time.Time                         `json:"verified_at,omitempty"`
}

type CustomerDeletionRequestResponse struct {
	ID           string                             `json:"id"`
	CustomerID   string                             `json:"customer_id"`
	ExternalID   string                             `json:"external_id"`
	SubjectRef   string                             `json:"subject_ref"`
	State        types.CustomerDeletionState        `json:"state"`
	RequestedAt  time.Time                          `json:"requested_at"`
	SuppressedAt *time.Time                         `json:"suppressed_at,omitempty"`
	RequestedVia types.CustomerDeletionRequestedVia `json:"requested_via"`
	Categories   []CustomerDeletionCategoryResponse `json:"categories"`
}

func NewCustomerDeletionRequestResponse(r *customerdeletion.CustomerDeletionRequest, categories []*customerdeletion.CustomerDeletionCategory) *CustomerDeletionRequestResponse {
	resp := &CustomerDeletionRequestResponse{
		ID:           r.ID,
		CustomerID:   r.CustomerID,
		ExternalID:   r.ExternalID,
		SubjectRef:   r.SubjectRef,
		State:        r.State,
		RequestedAt:  r.RequestedAt,
		SuppressedAt: r.SuppressedAt,
		RequestedVia: r.RequestedVia,
		Categories:   make([]CustomerDeletionCategoryResponse, 0, len(categories)),
	}
	for _, c := range categories {
		resp.Categories = append(resp.Categories, CustomerDeletionCategoryResponse{
			ID:          c.ID,
			Category:    c.Category,
			Disposition: c.Disposition,
			LegalBasis:  c.LegalBasis,
			VerifiedAt:  c.VerifiedAt,
		})
	}
	return resp
}
