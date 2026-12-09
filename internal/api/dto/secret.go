package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/secret"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

// CreateAPIKeyRequest represents the request to create a new API key
type CreateAPIKeyRequest struct {
	Name             string           `json:"name" binding:"required" validate:"required"`
	Type             types.SecretType `json:"type" binding:"required" validate:"required"`
	ExpiresAt        *time.Time       `json:"expires_at,omitempty"`
	ServiceAccountID string           `json:"service_account_id,omitempty"`
	AllowedCIDRs     []string         `json:"allowed_cidrs,omitempty"`
}

func (r *CreateAPIKeyRequest) Validate() error {
	err := validator.ValidateRequest(r)
	if err != nil {
		return err
	}

	if err := r.Type.Validate(); err != nil {
		return err
	}

	allowedSecretTypes := []types.SecretType{types.SecretTypePrivateKey, types.SecretTypePublishableKey}
	if !lo.Contains(allowedSecretTypes, r.Type) {
		return ierr.NewError("invalid secret type").
			WithHint("Invalid secret type").
			Mark(ierr.ErrValidation)
	}

	if len(r.AllowedCIDRs) > 0 && r.Type != types.SecretTypePrivateKey {
		return ierr.NewError("allowed_cidrs is only supported for private keys").
			WithHint("Remove allowed_cidrs or create a private_key").
			Mark(ierr.ErrValidation)
	}

	cidrs, err := secret.NormalizeAllowedCIDRs(r.AllowedCIDRs)
	if err != nil {
		return err
	}
	r.AllowedCIDRs = cidrs

	return nil
}

// UpdateAPIKeyRequest: empty list allows all IPs
type UpdateAPIKeyRequest struct {
	AllowedCIDRs []string `json:"allowed_cidrs" binding:"required" validate:"required"`
}

func (r *UpdateAPIKeyRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	cidrs, err := secret.NormalizeAllowedCIDRs(r.AllowedCIDRs)
	if err != nil {
		return err
	}
	r.AllowedCIDRs = cidrs

	return nil
}

// CreateIntegrationRequest represents the request to create/update an integration
type CreateIntegrationRequest struct {
	Name        string               `json:"name" binding:"required"`
	Provider    types.SecretProvider `json:"provider" binding:"required"`
	Credentials map[string]string    `json:"credentials" binding:"required"`
}

func (r *CreateIntegrationRequest) Validate() error {
	err := validator.ValidateRequest(r)
	if err != nil {
		return err
	}

	if r.Provider == types.SecretProviderFlexPrice {
		return ierr.NewError("flexprice provider is not allowed to be used for integrations").
			WithHint("Flexprice provider is not allowed to be used for integrations").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// SecretResponse represents a secret in responses
type SecretResponse struct {
	ID                 string               `json:"id"`
	Name               string               `json:"name"`
	Type               types.SecretType     `json:"type"`
	Provider           types.SecretProvider `json:"provider"`
	DisplayID          string               `json:"display_id"`
	Roles              []string             `json:"roles,omitempty"`                // RBAC roles
	UserType           types.UserType       `json:"user_type,omitempty"`            // "user" or "service_account"
	UserID             string               `json:"user_id,omitempty"`              // user or service account this key belongs to
	ServiceAccountName string               `json:"service_account_name,omitempty"` // name of the service account (populated for service_account user_type)
	ExpiresAt          *time.Time           `json:"expires_at,omitempty"`
	LastUsedAt         *time.Time           `json:"last_used_at,omitempty"`
	AllowedCIDRs       []string             `json:"allowed_cidrs"`
	Status             types.Status         `json:"status"`
	CreatedAt          time.Time            `json:"created_at"`
	UpdatedAt          time.Time            `json:"updated_at"`
}

// CreateAPIKeyResponse represents the response when creating a new API key
type CreateAPIKeyResponse struct {
	Secret SecretResponse `json:"secret"`
	APIKey string         `json:"api_key,omitempty"`
}

// ListSecretsResponse represents the response for listing secrets
// @name ListSecretsResponse
type ListSecretsResponse = types.ListResponse[*SecretResponse]

// ToSecretResponse converts a domain Secret to a SecretResponse
func ToSecretResponse(s *secret.Secret) *SecretResponse {
	if s == nil {
		return nil
	}

	return &SecretResponse{
		ID:           s.ID,
		Name:         s.Name,
		Type:         s.Type,
		Provider:     s.Provider,
		DisplayID:    s.DisplayID,
		Roles:        s.Roles,
		UserType:     types.UserType(s.UserType),
		UserID:       s.UserID,
		ExpiresAt:    s.ExpiresAt,
		LastUsedAt:   s.LastUsedAt,
		AllowedCIDRs: lo.Ternary(s.AllowedCIDRs == nil, []string{}, s.AllowedCIDRs),
		Status:       s.Status,
		CreatedAt:    s.CreatedAt,
		UpdatedAt:    s.UpdatedAt,
	}
}

// ToSecretResponseList converts a list of domain Secrets to SecretResponses
func ToSecretResponseList(secrets []*secret.Secret) []*SecretResponse {
	responses := make([]*SecretResponse, len(secrets))
	for i, s := range secrets {
		responses[i] = ToSecretResponse(s)
	}
	return responses
}

// LinkedIntegrationsResponse represents the response for listing linked integrations
type LinkedIntegrationsResponse struct {
	Providers []string `json:"providers"`
}
