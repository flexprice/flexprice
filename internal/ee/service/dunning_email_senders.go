package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	defaultEmailPurpose    = "default_billing"
	escalationEmailPurpose = "escalation"
)

type emailOAuthState struct {
	TenantID      string `json:"t"`
	EnvironmentID string `json:"e"`
	Provider      string `json:"p"`
	ReturnTo      string `json:"r"`
	IssuedAt      int64  `json:"i"`
}

func (s *reminderService) ListEmailSenders(ctx context.Context) (*dto.ListEmailSendersResponse, error) {
	connections, err := s.ConnectionRepo.ListAllPublished(ctx)
	if err != nil {
		return nil, err
	}
	resp := &dto.ListEmailSendersResponse{Senders: []dto.EmailSender{}}
	for _, conn := range connections {
		if conn.ProviderType != types.SecretProviderNylas {
			continue
		}
		metadata := conn.Metadata
		resp.Senders = append(resp.Senders, dto.EmailSender{
			ID: conn.ID, Provider: metadataString(metadata, "provider"),
			EmailAddress: metadataString(metadata, "email_address"),
			DisplayName:  metadataString(metadata, "display_name"),
			Purpose:      metadataString(metadata, "purpose"), Status: metadataString(metadata, "sender_status"),
			IsDefault: metadataBool(metadata, "is_default"),
		})
	}
	resp.Senders = append(resp.Senders, dto.EmailSender{
		ID: "resend_fallback", Provider: "resend",
		EmailAddress: s.Config.Email.SenderLocalPart + "@" + s.Config.Email.SenderDomain,
		DisplayName:  "Flexprice Default", Purpose: "fallback", Status: "built_in",
	})
	return resp, nil
}

func metadataString(metadata map[string]interface{}, key string) string {
	value, _ := metadata[key].(string)
	return value
}

func metadataBool(metadata map[string]interface{}, key string) bool {
	value, _ := metadata[key].(bool)
	return value
}

func (s *reminderService) StartEmailSenderOAuth(ctx context.Context, req *dto.StartEmailSenderOAuthRequest) (*dto.StartEmailSenderOAuthResponse, error) {
	cfg := s.Config.Email.Nylas
	if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.CallbackURL == "" {
		return nil, ierr.NewError("Nylas OAuth is not configured").WithHint("Configure the Nylas client ID, client secret and callback URL").Mark(ierr.ErrInvalidOperation)
	}
	if req.Provider != "google" && req.Provider != "microsoft" {
		return nil, ierr.NewError("unsupported mailbox provider").WithHint("provider must be google or microsoft").Mark(ierr.ErrValidation)
	}
	if req.ReturnTo != "settings" && req.ReturnTo != "integrations" {
		return nil, ierr.NewError("unsupported return destination").WithHint("return_to must be settings or integrations").Mark(ierr.ErrValidation)
	}
	state := emailOAuthState{
		TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
		Provider: req.Provider, ReturnTo: req.ReturnTo, IssuedAt: clock.Now().Unix(),
	}
	stateToken, err := signEmailOAuthState(state, cfg.ClientSecret)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Could not start mailbox authorization").Mark(ierr.ErrInternal)
	}
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = "https://api.us.nylas.com"
	}
	query := url.Values{
		"client_id": {cfg.ClientID}, "redirect_uri": {cfg.CallbackURL},
		"response_type": {"code"}, "provider": {req.Provider}, "state": {stateToken},
	}
	return &dto.StartEmailSenderOAuthResponse{AuthorizationURL: strings.TrimRight(baseURL, "/") + "/v3/connect/auth?" + query.Encode()}, nil
}

func signEmailOAuthState(state emailOAuthState, secret string) (string, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(data)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(encoded))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + signature, nil
}

func (s *reminderService) readEmailOAuthState(token string) (emailOAuthState, error) {
	var state emailOAuthState
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return state, fmt.Errorf("invalid state")
	}
	mac := hmac.New(sha256.New, []byte(s.Config.Email.Nylas.ClientSecret))
	_, _ = mac.Write([]byte(parts[0]))
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		return state, fmt.Errorf("invalid state signature")
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(data, &state) != nil {
		return state, fmt.Errorf("invalid state payload")
	}
	issuedAt := time.Unix(state.IssuedAt, 0)
	if state.TenantID == "" || state.EnvironmentID == "" || clock.Now().Sub(issuedAt) > 10*time.Minute || issuedAt.Sub(clock.Now()) > time.Minute {
		return state, fmt.Errorf("expired state")
	}
	if (state.Provider != "google" && state.Provider != "microsoft") || (state.ReturnTo != "settings" && state.ReturnTo != "integrations") {
		return state, fmt.Errorf("invalid state destination")
	}
	return state, nil
}

func (s *reminderService) CompleteEmailSenderOAuth(ctx context.Context, code, stateToken string) (string, error) {
	state, err := s.readEmailOAuthState(stateToken)
	if err != nil {
		return "", ierr.WithError(err).WithHint("Mailbox authorization expired or could not be verified").Mark(ierr.ErrValidation)
	}
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, state.TenantID), state.EnvironmentID)
	cfg := s.Config.Email.Nylas
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = "https://api.us.nylas.com"
	}
	grant, err := s.exchangeEmailOAuthCode(ctx, baseURL, code)
	if err != nil {
		return "", err
	}
	grantInfo, err := s.getNylasGrant(ctx, baseURL, grant.GrantID)
	if err != nil {
		return "", err
	}
	connections, err := s.ConnectionRepo.ListAllPublished(ctx)
	if err != nil {
		return "", err
	}
	for _, conn := range connections {
		if conn.ProviderType == types.SecretProviderNylas && strings.EqualFold(metadataString(conn.Metadata, "email_address"), grantInfo.Data.Email) {
			if metadataString(conn.Metadata, "sender_status") == "connected" {
				return s.emailSenderReturnURL(state.ReturnTo, "already_connected"), nil
			}
			// Reconnecting a mailbox whose grant expired keeps its purpose, default flag and threads.
			encrypted, err := s.EncryptionService.Encrypt(grant.GrantID)
			if err != nil {
				return "", ierr.WithError(err).WithHint("Could not store the mailbox grant").Mark(ierr.ErrInternal)
			}
			conn.EncryptedSecretData.Nylas = &types.NylasConnectionMetadata{GrantID: encrypted}
			conn.Metadata["grant_hash"] = s.EncryptionService.Hash(grant.GrantID)
			conn.Metadata["sender_status"] = "connected"
			if err := s.ConnectionRepo.Update(ctx, conn); err != nil {
				return "", err
			}
			return s.emailSenderReturnURL(state.ReturnTo, "connected"), nil
		}
	}
	connectedMailboxes := 0
	for _, conn := range connections {
		if conn.ProviderType == types.SecretProviderNylas {
			connectedMailboxes++
		}
	}
	purpose := escalationEmailPurpose
	isDefault := connectedMailboxes == 0
	if isDefault {
		purpose = defaultEmailPurpose
	}
	metadata := map[string]interface{}{
		"provider": state.Provider, "email_address": grantInfo.Data.Email, "display_name": grantInfo.Data.Name,
		"purpose": purpose, "sender_status": "connected", "is_default": isDefault,
		"grant_hash": s.EncryptionService.Hash(grant.GrantID),
	}
	_, err = NewConnectionService(s.ServiceParams, s.EncryptionService).CreateConnection(ctx, dto.CreateConnectionRequest{
		Name: grantInfo.Data.Email, ProviderType: types.SecretProviderNylas,
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: grant.GrantID}},
		Metadata:            metadata,
	})
	if err != nil {
		return "", err
	}
	return s.emailSenderReturnURL(state.ReturnTo, "connected"), nil
}

type nylasTokenResponse struct {
	GrantID string `json:"grant_id"`
}

func (s *reminderService) exchangeEmailOAuthCode(ctx context.Context, baseURL, code string) (*nylasTokenResponse, error) {
	payload, err := json.Marshal(map[string]string{
		"client_id": s.Config.Email.Nylas.ClientID, "client_secret": s.Config.Email.Nylas.APIKey,
		"grant_type": "authorization_code", "code": code, "redirect_uri": s.Config.Email.Nylas.CallbackURL,
	})
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/v3/connect/token", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var result nylasTokenResponse
	if response.StatusCode < 200 || response.StatusCode >= 300 || json.NewDecoder(response.Body).Decode(&result) != nil || result.GrantID == "" {
		return nil, ierr.NewError("Nylas authorization exchange failed").WithHint("Could not complete mailbox authorization").Mark(ierr.ErrServiceUnavailable)
	}
	return &result, nil
}

type nylasGrantInfo struct {
	Data struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		Provider string `json:"provider"`
	} `json:"data"`
}

func (s *reminderService) getNylasGrant(ctx context.Context, baseURL, grantID string) (*nylasGrantInfo, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v3/grants/"+url.PathEscape(grantID), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+s.Config.Email.Nylas.APIKey)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var result nylasGrantInfo
	if response.StatusCode < 200 || response.StatusCode >= 300 || json.NewDecoder(response.Body).Decode(&result) != nil || result.Data.Email == "" {
		return nil, ierr.NewError("Nylas mailbox details unavailable").WithHint("Could not read the connected mailbox identity").Mark(ierr.ErrServiceUnavailable)
	}
	return &result, nil
}

func (s *reminderService) emailSenderReturnURL(returnTo, result string) string {
	path := "/settings?section=notifications&tab=emails"
	separator := "&"
	if returnTo == "integrations" {
		path = "/integrations"
		separator = "?"
	}
	return strings.TrimRight(s.Config.CustomerPortal.URL, "/") + path + separator + "email_connection=" + url.QueryEscape(result)
}

func (s *reminderService) UpdateEmailSender(ctx context.Context, id string, req *dto.UpdateEmailSenderRequest) error {
	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		return err
	}
	if conn.ProviderType != types.SecretProviderNylas {
		return ierr.NewError("email sender not found").WithHint("Email sender was not found").Mark(ierr.ErrNotFound)
	}
	if req.Purpose != "" && req.Purpose != defaultEmailPurpose && req.Purpose != escalationEmailPurpose {
		return ierr.NewError("invalid email sender purpose").WithHint("purpose must be default_billing or escalation").Mark(ierr.ErrValidation)
	}
	if req.Purpose != "" {
		if conn.Metadata == nil {
			conn.Metadata = map[string]interface{}{}
		}
		conn.Metadata["purpose"] = req.Purpose
	}
	if req.IsDefault != nil {
		if conn.Metadata == nil {
			conn.Metadata = map[string]interface{}{}
		}
		if *req.IsDefault {
			connections, err := s.ConnectionRepo.ListAllPublished(ctx)
			if err != nil {
				return err
			}
			for _, existing := range connections {
				if existing.ProviderType == types.SecretProviderNylas && existing.ID != id && metadataBool(existing.Metadata, "is_default") {
					existing.Metadata["is_default"] = false
					if err := s.ConnectionRepo.Update(ctx, existing); err != nil {
						return err
					}
				}
			}
		}
		conn.Metadata["is_default"] = *req.IsDefault
	}
	return s.ConnectionRepo.Update(ctx, conn)
}

func (s *reminderService) DeleteEmailSender(ctx context.Context, id string) error {
	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		return err
	}
	if conn.ProviderType != types.SecretProviderNylas {
		return ierr.NewError("email sender not found").WithHint("Email sender was not found").Mark(ierr.ErrNotFound)
	}
	// Revoke the grant so Nylas stops reading the mailbox; the connection is archived even if Nylas is unreachable.
	if _, grantID, err := nylasGrant(ctx, s.ServiceParams, id); err == nil {
		if client, err := nylasClient(s.ServiceParams); err == nil {
			if err := client.RevokeGrant(ctx, grantID); err != nil {
				s.Logger.Error(ctx, "failed to revoke Nylas grant", "error", err, "connection_id", id)
			}
		}
	}
	conn.Status = types.StatusArchived
	return s.ConnectionRepo.Delete(ctx, conn)
}
