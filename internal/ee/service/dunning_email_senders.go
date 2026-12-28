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
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	defaultEmailPurpose    = "default_billing"
	escalationEmailPurpose = "escalation"
)

type emailOAuthState struct {
	TenantID      string `json:"t"`
	EnvironmentID string `json:"e"`
	UserID        string `json:"u"`
	Provider      string `json:"p"`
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
	// The built-in sender is listed only where this deployment actually sends through Resend.
	if s.Config.Email.IsProviderConfigured() && s.Config.Email.Provider == string(types.EmailProviderResend) {
		resp.Senders = append(resp.Senders, dto.EmailSender{
			ID: "resend_fallback", Provider: string(types.EmailProviderResend),
			EmailAddress: s.Config.Email.SenderLocalPart + "@" + s.Config.Email.SenderDomain,
			DisplayName:  "Flexprice Default", Purpose: "fallback", Status: "built_in",
		})
	}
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
	// The webhook secret is required too: without it no reply notification can be verified, so a mailbox would
	// send reminders whose replies never come back. The API key completes the code exchange.
	if cfg.APIKey == "" || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.CallbackURL == "" || cfg.WebhookSecret == "" || cfg.ConsoleURL == "" {
		return nil, ierr.NewError("Nylas OAuth is not configured").WithHint("Configure the Nylas API key, client ID, client secret, callback URL, webhook secret and console URL").Mark(ierr.ErrInvalidOperation)
	}
	if req.Provider != "google" && req.Provider != "microsoft" {
		return nil, ierr.NewError("unsupported mailbox provider").WithHint("provider must be google or microsoft").Mark(ierr.ErrValidation)
	}
	state := emailOAuthState{
		TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx), UserID: types.GetUserID(ctx),
		Provider: req.Provider, IssuedAt: clock.Now().Unix(),
	}
	stateToken, err := signEmailOAuthState(state, cfg.ClientSecret)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Could not start mailbox authorization").Mark(ierr.ErrInternal)
	}
	baseURL, err := nylasBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	// The authorization code and state travel to the callback, then on to the console, so neither hop may be plain HTTP.
	if err := nylas.ValidateBaseURL(cfg.CallbackURL); err != nil {
		return nil, ierr.WithError(err).WithHint("The callback URL for mailbox authorization must use https").Mark(ierr.ErrInvalidOperation)
	}
	if err := nylas.ValidateBaseURL(cfg.ConsoleURL); err != nil {
		return nil, ierr.WithError(err).WithHint("The console URL for mailbox authorization must use https").Mark(ierr.ErrInvalidOperation)
	}
	query := url.Values{
		"client_id": {cfg.ClientID}, "redirect_uri": {cfg.CallbackURL},
		"response_type": {"code"}, "provider": {req.Provider}, "state": {stateToken},
	}
	return &dto.StartEmailSenderOAuthResponse{AuthorizationURL: strings.TrimRight(baseURL, "/") + "/v3/connect/auth?" + query.Encode()}, nil
}

// nylasOAuthHTTPClient bounds the code exchange and grant lookup so a slow Nylas cannot hold the request.
var nylasOAuthHTTPClient = &http.Client{Timeout: 15 * time.Second, CheckRedirect: nylas.CheckRedirect}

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
	// Without a secret any caller could sign a state with the empty key; refuse rather than verify against it.
	if s.Config.Email.Nylas.ClientSecret == "" {
		return state, fmt.Errorf("mailbox authorization is not configured")
	}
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
	if state.Provider != "google" && state.Provider != "microsoft" {
		return state, fmt.Errorf("invalid state provider")
	}
	return state, nil
}

// EmailSenderOAuthCallback is where Nylas sends the browser back. It does not connect anything: it hands the code to
// the console, whose signed-in user completes the connection, so an authorization link started by someone else
// cannot attach a mailbox to their tenant.
func (s *reminderService) EmailSenderOAuthCallback(code, stateToken, providerError string) (string, error) {
	if _, err := s.readEmailOAuthState(stateToken); err != nil {
		return "", ierr.WithError(err).WithHint("Mailbox authorization expired or could not be verified").Mark(ierr.ErrValidation)
	}
	if code == "" || providerError != "" {
		return s.emailSenderReturnURL(url.Values{"email_connection": {"failed"}}), nil
	}
	return s.emailSenderReturnURL(url.Values{"email_oauth_code": {code}, "email_oauth_state": {stateToken}}), nil
}

// CompleteEmailSenderOAuth connects the mailbox of an authorization the calling user started in this environment.
func (s *reminderService) CompleteEmailSenderOAuth(ctx context.Context, req *dto.CompleteEmailSenderOAuthRequest) (*dto.CompleteEmailSenderOAuthResponse, error) {
	state, err := s.readEmailOAuthState(req.State)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Mailbox authorization expired or could not be verified").Mark(ierr.ErrValidation)
	}
	if state.TenantID != types.GetTenantID(ctx) || state.EnvironmentID != types.GetEnvironmentID(ctx) || state.UserID != types.GetUserID(ctx) {
		return nil, ierr.NewError("mailbox authorization belongs to another session").
			WithHint("Start connecting the mailbox again from this account").
			Mark(ierr.ErrPermissionDenied)
	}
	result, err := s.connectEmailSender(ctx, req.Code, state)
	if err != nil {
		return nil, err
	}
	return &dto.CompleteEmailSenderOAuthResponse{Result: result}, nil
}

// nylasBaseURL is the configured Nylas API base, held to the client's rule: the OAuth requests carry the client
// secret, so they must not go over plain HTTP either.
func nylasBaseURL(configured string) (string, error) {
	if configured == "" {
		configured = nylas.DefaultBaseURL
	}
	if err := nylas.ValidateBaseURL(configured); err != nil {
		return "", ierr.WithError(err).WithHint("The Nylas base URL must use https").Mark(ierr.ErrInvalidOperation)
	}
	return configured, nil
}

// connectEmailSender exchanges the code and stores the mailbox, reporting connected or already_connected.
func (s *reminderService) connectEmailSender(ctx context.Context, code string, state emailOAuthState) (string, error) {
	cfg := s.Config.Email.Nylas
	baseURL, err := nylasBaseURL(cfg.BaseURL)
	if err != nil {
		return "", err
	}
	grant, err := s.exchangeEmailOAuthCode(ctx, baseURL, code)
	if err != nil {
		return "", err
	}
	// Stored under the grant's lock, which removing a mailbox holds while it revokes: the grant is read at Nylas
	// after the lock is taken, so one revoked meanwhile fails here instead of being stored on a live mailbox.
	var result string
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		lockKey := nylasGrantLockKey(s.EncryptionService.Hash(grant.GrantID))
		if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: lockKey, Timeout: lo.ToPtr(nylasGrantLockWait)}); err != nil {
			return ierr.WithError(err).WithHint("The mailbox is being updated; try connecting it again").Mark(ierr.ErrServiceUnavailable)
		}
		if err := lockMailboxDefaults(txCtx, s.ServiceParams); err != nil {
			return err
		}
		result, err = s.storeEmailSender(txCtx, baseURL, grant.GrantID, state)
		return err
	})
	if ierr.IsAlreadyExists(err) {
		// A concurrent authorization of the same mailbox connected it first.
		return "already_connected", nil
	}
	if err != nil {
		// A rollback does not undo the authorization at Nylas, so the grant would be left with no mailbox to remove.
		s.revokeUnheldGrant(context.WithoutCancel(ctx), grant.GrantID)
	}
	return result, err
}

// revokeUnheldGrant revokes a grant that could not be stored, unless a mailbox in any environment holds it. Best
// effort: reconnecting the mailbox gets the same grant back and stores it.
func (s *reminderService) revokeUnheldGrant(ctx context.Context, grantID string) {
	hash := s.EncryptionService.Hash(grantID)
	client, err := nylasClient(s.ServiceParams)
	if err == nil {
		err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
			if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: nylasGrantLockKey(hash), Timeout: lo.ToPtr(nylasGrantLockWait)}); err != nil {
				return err
			}
			return revokeGrantIfUnshared(txCtx, s.ServiceParams, client, "", grantID, hash)
		})
	}
	if err != nil {
		s.Logger.Error(ctx, "failed to revoke an unstored Nylas grant", "error", err)
	}
}

// revokeGrantIfUnshared revokes grantID at Nylas unless a published mailbox other than connectionID holds it. The
// caller holds the grant's lock, so no mailbox can store the grant between the check and the revoke.
func revokeGrantIfUnshared(ctx context.Context, p ServiceParams, client *nylas.Client, connectionID, grantID, grantHash string) error {
	shared, err := grantHeldElsewhere(ctx, p, connectionID, grantHash)
	if err != nil || shared {
		return err
	}
	return client.RevokeGrant(ctx, grantID)
}

// storeEmailSender stores the mailbox for a newly authorized grant, reconnecting the one already stored for it.
func (s *reminderService) storeEmailSender(ctx context.Context, baseURL, grantID string, state emailOAuthState) (string, error) {
	grant := &nylasTokenResponse{GrantID: grantID}
	grantInfo, err := s.getNylasGrant(ctx, baseURL, grant.GrantID)
	if err != nil {
		return "", err
	}
	// Read from the database, not the cached published list, so a mailbox marked for reauthorization is seen.
	connections, err := s.ConnectionRepo.List(ctx, types.NewNoLimitConnectionFilter())
	if err != nil {
		return "", err
	}
	for _, conn := range connections {
		if conn.ProviderType == types.SecretProviderNylas && strings.EqualFold(metadataString(conn.Metadata, "email_address"), grantInfo.Data.Email) {
			// Nylas keeps the grant ID when an expired grant is reauthorized and issues a new one after a delete, so a
			// different grant replaces the stored one even while the mailbox still reads as connected.
			if metadataString(conn.Metadata, "sender_status") == "connected" && metadataString(conn.Metadata, "grant_hash") == s.EncryptionService.Hash(grant.GrantID) {
				return "already_connected", nil
			}
			// Reconnecting a mailbox whose grant expired keeps its purpose, default flag and threads.
			encrypted, err := s.EncryptionService.Encrypt(grant.GrantID)
			if err != nil {
				return "", ierr.WithError(err).WithHint("Could not store the mailbox grant").Mark(ierr.ErrInternal)
			}
			secret := conn.EncryptedSecretData
			secret.Nylas = &types.NylasConnectionMetadata{GrantID: encrypted}
			patch := map[string]interface{}{"grant_hash": s.EncryptionService.Hash(grant.GrantID), "sender_status": "connected"}
			// Purpose and default flag are left as stored, in case Settings changed them meanwhile.
			if err := patchMailboxMetadata(ctx, s.ServiceParams, conn, patch, &secret); err != nil {
				return "", err
			}
			return "connected", nil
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
	return "connected", nil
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
	response, err := nylasOAuthHTTPClient.Do(request)
	if err != nil {
		return nil, nylas.TransportError(err)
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
	response, err := nylasOAuthHTTPClient.Do(request)
	if err != nil {
		return nil, nylas.TransportError(err)
	}
	defer response.Body.Close()
	var result nylasGrantInfo
	if response.StatusCode < 200 || response.StatusCode >= 300 || json.NewDecoder(response.Body).Decode(&result) != nil || result.Data.Email == "" {
		return nil, ierr.NewError("Nylas mailbox details unavailable").WithHint("Could not read the connected mailbox identity").Mark(ierr.ErrServiceUnavailable)
	}
	return &result, nil
}

// emailSenderReturnURL is the console's Integrations page, where mailboxes are connected and managed.
func (s *reminderService) emailSenderReturnURL(params url.Values) string {
	return strings.TrimRight(s.Config.Email.Nylas.ConsoleURL, "/") + "/integrations?" + params.Encode()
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
	// Only the edited keys are written: a whole-row update could put back a grant a concurrent reconnect replaced.
	patch := map[string]interface{}{}
	if req.Purpose != "" {
		patch["purpose"] = req.Purpose
	}
	if req.IsDefault == nil {
		if len(patch) == 0 {
			return nil
		}
		return patchMailboxMetadata(ctx, s.ServiceParams, conn, patch, nil)
	}
	patch["is_default"] = *req.IsDefault
	// Demoting the old default and promoting this one commit together, so reminders never find no default. WithMode
	// holds off billing entity enablement, and the mailbox is read again inside it, so its owner cannot change
	// between reading it and demoting that owner's default. Locks are taken in the order connecting takes them.
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockMailboxDefaults(txCtx, s.ServiceParams); err != nil {
			return err
		}
		return NewBillingEntityService(s.ServiceParams).WithMode(txCtx, func(modeCtx context.Context, _ types.BillingEntityMode) error {
			return s.setDefaultEmailSender(modeCtx, id, *req.IsDefault, patch)
		})
	})
}

// setDefaultEmailSender writes patch to the mailbox, first demoting its owner's other default when promoting it.
func (s *reminderService) setDefaultEmailSender(ctx context.Context, id string, promote bool, patch map[string]interface{}) error {
	conn, err := s.ConnectionRepo.GetForUpdate(ctx, id)
	if err != nil {
		return err
	}
	if promote {
		connections, err := s.ConnectionRepo.List(ctx, types.NewNoLimitConnectionFilter())
		if err != nil {
			return err
		}
		for _, existing := range connections {
			// Each billing entity, and the environment-wide scope, keeps its own default.
			sameOwner := lo.FromPtr(existing.BillingEntityID) == lo.FromPtr(conn.BillingEntityID)
			if existing.ProviderType == types.SecretProviderNylas && existing.ID != id && sameOwner && metadataBool(existing.Metadata, "is_default") {
				if err := patchMailboxMetadata(ctx, s.ServiceParams, existing, map[string]interface{}{"is_default": false}, nil); err != nil {
					return err
				}
			}
		}
	}
	return patchMailboxMetadata(ctx, s.ServiceParams, conn, patch, nil)
}

func (s *reminderService) DeleteEmailSender(ctx context.Context, id string) error {
	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		return err
	}
	if conn.ProviderType != types.SecretProviderNylas {
		return ierr.NewError("email sender not found").WithHint("Email sender was not found").Mark(ierr.ErrNotFound)
	}
	// The grant is read from the row, even while the mailbox awaits reauthorization, so removing it revokes the grant.
	grantID, grantErr := s.storedGrantID(conn)
	readHash := metadataString(conn.Metadata, "grant_hash") // still fenced when the grant cannot be read
	if grantErr == nil {
		readHash = s.EncryptionService.Hash(grantID)
	}
	// Without Nylas configured the grant cannot be revoked, which must not stop the mailbox being removed.
	client, clientErr := nylasClient(s.ServiceParams)
	if clientErr != nil && grantErr == nil {
		s.Logger.Error(ctx, "removing a mailbox without revoking its grant", "error", clientErr, "connection_id", id)
	}
	ctx = connection.WithOwner(ctx, conn)
	if readHash == "" {
		conn.Status = types.StatusArchived
		return s.ConnectionRepo.Delete(ctx, conn)
	}
	// A revoke cannot roll back with the database, so the mailbox is first marked as needing reconnection: a removal
	// that stops after the revoke leaves a mailbox nothing sends from and that reads as such, and removing it again
	// finishes. Each step rechecks, under the grant's lock, that the mailbox still holds the grant it read.
	if err := s.underGrantLock(ctx, id, readHash, func(txCtx context.Context) error {
		return patchMailboxMetadata(txCtx, s.ServiceParams, conn, map[string]interface{}{"sender_status": "reauth_required"}, nil)
	}); err != nil {
		return err
	}
	conn.Status = types.StatusArchived
	// Not cancelled with the request, so a revoke Nylas applied is followed by the archive.
	return s.underGrantLock(context.WithoutCancel(ctx), id, readHash, func(txCtx context.Context) error {
		if grantErr == nil && clientErr == nil {
			if err := revokeGrantIfUnshared(txCtx, s.ServiceParams, client, id, grantID, readHash); err != nil {
				return ierr.WithError(err).WithHint("Could not disconnect the mailbox; try removing it again").Mark(ierr.ErrServiceUnavailable)
			}
		}
		return s.ConnectionRepo.Delete(txCtx, conn)
	})
}

// storedGrantID decrypts the grant stored on a mailbox, whatever its sender status.
func (s *reminderService) storedGrantID(conn *connection.Connection) (string, error) {
	if conn.EncryptedSecretData.Nylas == nil || conn.EncryptedSecretData.Nylas.GrantID == "" {
		return "", ierr.NewError("mailbox has no grant").Mark(ierr.ErrNotFound)
	}
	return s.EncryptionService.Decrypt(conn.EncryptedSecretData.Nylas.GrantID)
}

// underGrantLock runs fn in a transaction holding the grant's lock, once the mailbox is confirmed to still hold the
// grant. Removals and connections of a grant take its lock, so two removals cannot each see the other as its holder.
func (s *reminderService) underGrantLock(ctx context.Context, id, grantHash string, fn func(context.Context) error) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: nylasGrantLockKey(grantHash), Timeout: lo.ToPtr(nylasGrantLockWait)}); err != nil {
			return ierr.WithError(err).WithHint("The mailbox is being updated; try removing it again").Mark(ierr.ErrServiceUnavailable)
		}
		current, err := mailboxHoldsGrant(txCtx, s.ServiceParams, id, grantHash, true)
		if err != nil {
			return err
		}
		if !current {
			return ierr.NewError("email sender changed").
				WithHint("The mailbox was reconnected while it was being removed; try removing it again").
				Mark(ierr.ErrVersionConflict)
		}
		return fn(txCtx)
	})
}

// nylasGrantLockWait bounds the wait for a grant's lock, held only while a mailbox is stored or its grant revoked.
var nylasGrantLockWait = 10 * time.Second

// lockMailboxDefaults serializes the changes that pick the default mailbox in this tenant and environment, so two
// concurrent connections or edits cannot each find no default and both become it.
func lockMailboxDefaults(ctx context.Context, p ServiceParams) error {
	key := "nylas_default:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx)
	if err := p.DB.LockWithWait(ctx, postgres.LockRequest{Key: key, Timeout: lo.ToPtr(nylasGrantLockWait)}); err != nil {
		return ierr.WithError(err).WithHint("Email senders are being updated; try again").Mark(ierr.ErrServiceUnavailable)
	}
	return nil
}

// nylasGrantLockKey is the advisory lock taken while a Nylas grant is stored on a mailbox or revoked.
func nylasGrantLockKey(grantHash string) string {
	return "nylas_grant:" + grantHash
}

// mailboxHoldsGrant locks the mailbox's row until the transaction ends, shared unless forUpdate, and reports whether it
// is still published with the grant whose hash is grantHash. A missing mailbox does not hold it.
func mailboxHoldsGrant(ctx context.Context, p ServiceParams, id, grantHash string, forUpdate bool) (bool, error) {
	get := p.ConnectionRepo.GetForShare
	if forUpdate {
		get = p.ConnectionRepo.GetForUpdate
	}
	conn, err := get(ctx, id)
	if ierr.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return conn.Status == types.StatusPublished && metadataString(conn.Metadata, "grant_hash") == grantHash, nil
}

// patchMailboxMetadata writes patch, and secret when not nil, over the stored mailbox read under its row lock, so keys
// patch does not name keep their stored values: a concurrent reconnect's grant is never written back stale. conn is
// updated to match.
func patchMailboxMetadata(ctx context.Context, p ServiceParams, conn *connection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error {
	return p.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := p.ConnectionRepo.GetForUpdate(txCtx, conn.ID)
		if err != nil {
			return err
		}
		if cur.Status != types.StatusPublished {
			return ierr.NewError("connection not found").WithHintf("Connection with ID %s was not found", conn.ID).Mark(ierr.ErrNotFound)
		}
		cur.Metadata = lo.Assign(map[string]interface{}{}, cur.Metadata, patch)
		if secret != nil {
			cur.EncryptedSecretData = *secret
		}
		cur.UpdatedAt, cur.UpdatedBy = clock.Now(), types.GetUserID(txCtx)
		if err := p.ConnectionRepo.Update(txCtx, cur); err != nil {
			return err
		}
		conn.Metadata, conn.EncryptedSecretData = cur.Metadata, cur.EncryptedSecretData
		return nil
	})
}

// grantHeldElsewhere reports whether a published Nylas connection other than connectionID, in any tenant or
// environment, holds the grant whose hash is grantHash. It counts, so no other tenant's row data is read.
func grantHeldElsewhere(ctx context.Context, p ServiceParams, connectionID, grantHash string) (bool, error) {
	n, err := p.ConnectionRepo.Count(ctx, &types.ConnectionFilter{
		ProviderType: types.SecretProviderNylas, GrantHash: grantHash, ExcludeConnectionIDs: []string{connectionID}, AcrossTenants: true,
	})
	return n > 0, err
}
