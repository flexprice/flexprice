package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

type mailboxOAuthState struct {
	TenantID      string                `json:"t"`
	EnvironmentID string                `json:"e"`
	UserID        string                `json:"u"`
	Provider      types.MailboxProvider `json:"p"`
	IssuedAt      int64                 `json:"i"`
}

func (s *mailboxService) StartOAuth(ctx context.Context, req *dto.StartMailboxOAuthRequest) (*dto.StartMailboxOAuthResponse, error) {
	cfg := s.config.Email.Nylas

	// Without the webhook secret no reply could be verified, so reminders' replies would never come back.
	if s.client == nil || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.WebhookSecret == "" || cfg.RedirectURL == "" {
		return nil, ierr.NewError("Nylas OAuth is not configured").
			WithHint("Configure the Nylas API key, client ID, client secret, webhook secret and redirect URL").
			Mark(ierr.ErrInvalidOperation)
	}

	// The code travels to the redirect URL in the browser; refused here, not at client build, so connected
	// mailboxes keep working.
	if err := nylas.ValidateBaseURL(cfg.RedirectURL); err != nil {
		return nil, ierr.WithError(err).
			WithHint("The Nylas redirect URL must use https").
			Mark(ierr.ErrInvalidOperation)
	}

	if err := req.Provider.Validate(); err != nil {
		return nil, err
	}

	stateToken, err := s.signOAuthState(mailboxOAuthState{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Provider:      req.Provider,
		IssuedAt:      clock.Now().Unix(),
	})
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Could not start mailbox authorization").Mark(ierr.ErrInternal)
	}

	query := url.Values{
		"client_id":     {cfg.ClientID},
		"redirect_uri":  {cfg.RedirectURL},
		"response_type": {"code"},
		"provider":      {string(req.Provider)},
		"state":         {stateToken},
	}

	return &dto.StartMailboxOAuthResponse{AuthorizationURL: s.client.AuthorizationURL(query)}, nil
}

func (s *mailboxService) signOAuthState(state mailboxOAuthState) (string, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return "", err
	}

	encoded := base64.RawURLEncoding.EncodeToString(data)
	mac := hmac.New(sha256.New, []byte(s.config.Email.Nylas.ClientSecret))
	_, _ = mac.Write([]byte(encoded))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return encoded + "." + signature, nil
}

func (s *mailboxService) readOAuthState(token string) (mailboxOAuthState, error) {
	var state mailboxOAuthState

	// Without a secret any caller could sign a state with the empty key; refuse rather than verify against it.
	if s.config.Email.Nylas.ClientSecret == "" {
		return state, ierr.NewError("mailbox authorization is not configured").Mark(ierr.ErrValidation)
	}

	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return state, ierr.NewError("invalid state").Mark(ierr.ErrValidation)
	}

	mac := hmac.New(sha256.New, []byte(s.config.Email.Nylas.ClientSecret))
	_, _ = mac.Write([]byte(parts[0]))

	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		return state, ierr.NewError("invalid state signature").Mark(ierr.ErrValidation)
	}

	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(data, &state) != nil {
		return state, ierr.NewError("invalid state payload").Mark(ierr.ErrValidation)
	}

	issuedAt := time.Unix(state.IssuedAt, 0)
	if state.TenantID == "" || state.EnvironmentID == "" || clock.Now().Sub(issuedAt) > 10*time.Minute || issuedAt.Sub(clock.Now()) > time.Minute {
		return state, ierr.NewError("expired state").Mark(ierr.ErrValidation)
	}

	if state.Provider.Validate() != nil {
		return state, ierr.NewError("invalid state provider").Mark(ierr.ErrValidation)
	}

	return state, nil
}

func (s *mailboxService) CompleteOAuth(ctx context.Context, req *dto.CompleteMailboxOAuthRequest) (*dto.CompleteMailboxOAuthResponse, error) {
	state, err := s.readOAuthState(req.State)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Mailbox authorization expired or could not be verified").Mark(ierr.ErrValidation)
	}

	if state.TenantID != types.GetTenantID(ctx) || state.EnvironmentID != types.GetEnvironmentID(ctx) || state.UserID != types.GetUserID(ctx) {
		return nil, ierr.NewError("mailbox authorization belongs to another session").
			WithHint("Start connecting the mailbox again from this account").
			Mark(ierr.ErrPermissionDenied)
	}

	// Taken before the exchange, so a grant deleted or expired once it was issued is newer than its authorization.
	result, err := s.connectGrant(ctx, req.Code, state, clock.Now())
	if err != nil {
		return nil, err
	}

	return &dto.CompleteMailboxOAuthResponse{Result: result}, nil
}

func (s *mailboxService) connectGrant(ctx context.Context, code string, state mailboxOAuthState, authorizedAt time.Time) (types.MailboxConnectResult, error) {
	client, err := requireNylasClient(s.client)
	if err != nil {
		return "", err
	}

	authorized := authorizedAt.UTC().Format(time.RFC3339)

	grantID, err := client.ExchangeCode(ctx, s.config.Email.Nylas.ClientID, code, s.config.Email.Nylas.RedirectURL)
	if err != nil {
		return "", s.nylasOAuthError(ctx, err, "Could not complete mailbox authorization; try again shortly")
	}

	// The grant is read at Nylas after the grant lock is taken, so one revoked meanwhile fails instead of being stored.
	var result types.MailboxConnectResult

	err = s.db.WithTx(ctx, func(txCtx context.Context) error {
		lock := postgres.LockRequest{Key: grantLockKeyPrefix + s.encryption.Hash(grantID), Timeout: lo.ToPtr(mailboxLockWait)}
		if err := s.db.LockWithWait(txCtx, lock); err != nil {
			return ierr.WithError(err).WithHint("The mailbox is being updated; try connecting it again").Mark(ierr.ErrServiceUnavailable)
		}

		result, err = s.storeGrant(txCtx, client, grantID, authorized, state)

		return err
	})

	if ierr.IsAlreadyExists(err) {
		// A concurrent authorization of the same mailbox connected it first.
		return types.MailboxAlreadyConnected, nil
	}

	if err != nil {
		// A rollback does not undo the authorization at Nylas, so the grant would be left with no mailbox to remove.
		s.revokeUnheldGrant(context.WithoutCancel(ctx), grantID)
	}

	return result, err
}

// revokeUnheldGrant is best effort: reconnecting the mailbox gets the same grant back.
func (s *mailboxService) revokeUnheldGrant(ctx context.Context, grantID string) {
	hash := s.encryption.Hash(grantID)

	client, err := requireNylasClient(s.client)
	if err == nil {
		err = s.db.WithTx(ctx, func(txCtx context.Context) error {
			lock := postgres.LockRequest{Key: grantLockKeyPrefix + hash, Timeout: lo.ToPtr(mailboxLockWait)}
			if err := s.db.LockWithWait(txCtx, lock); err != nil {
				return err
			}

			return s.revokeGrantIfUnshared(txCtx, client, "", grantID, hash)
		})
	}

	if err != nil {
		s.logger.Error(ctx, "failed to revoke an unstored Nylas grant", "error", err)
	}
}

// storeGrant stamps authorizedAt, read before the code exchange, on every authorization, the same grant's
// included, so an expiry or deletion Nylas raised before it is ignored and any raised after it is not.
func (s *mailboxService) storeGrant(ctx context.Context, client nylas.Client, grantID, authorizedAt string, state mailboxOAuthState) (types.MailboxConnectResult, error) {
	mailbox, err := client.GetGrant(ctx, grantID)
	if err != nil {
		return "", s.nylasOAuthError(ctx, err, "Could not read the connected mailbox; try connecting it again")
	}

	// Read from the database, not the cached published list, so a mailbox marked for reauthorization is seen.
	existing, err := s.connections.List(ctx, types.NewNoLimitConnectionFilter())
	if err != nil {
		return "", err
	}

	grantHash := s.encryption.Hash(grantID)

	for _, conn := range existing {
		if conn.ProviderType != types.SecretProviderNylas || !strings.EqualFold(utils.MapString(conn.Metadata, types.MailboxMetaEmailAddress), mailbox.Email) {
			continue
		}

		// A removal under way would revoke the grant this reconnect stores, so the reconnect waits for it to finish.
		if conn.MailboxStatus() == types.MailboxStatusDisconnected {
			return "", ierr.NewError("mailbox is being removed").
				WithHint("This mailbox is being disconnected. Finish removing it, then connect it again").
				Mark(ierr.ErrVersionConflict)
		}

		// Nylas keeps the grant ID when an expired grant is reauthorized and issues a new one after a delete, so a
		// different grant replaces the stored one even while the mailbox still reads as connected.
		if conn.MailboxStatus() == types.MailboxStatusConnected && utils.MapString(conn.Metadata, types.MailboxMetaGrantHash) == grantHash {
			if err := s.patchMetadata(ctx, conn, map[string]interface{}{types.MailboxMetaAuthorizedAt: authorizedAt}, nil); err != nil {
				return "", err
			}

			return types.MailboxAlreadyConnected, nil
		}

		encrypted, err := s.encryption.Encrypt(grantID)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Could not store the mailbox grant").Mark(ierr.ErrInternal)
		}

		secret := conn.EncryptedSecretData
		secret.Nylas = &types.NylasConnectionMetadata{GrantID: encrypted}

		patch := map[string]interface{}{
			types.MailboxMetaGrantHash:    grantHash,
			types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected),
			types.MailboxMetaAuthorizedAt: authorizedAt,
		}
		if err := s.patchMetadata(ctx, conn, patch, &secret); err != nil {
			return "", err
		}

		return types.MailboxConnected, nil
	}

	metadata := map[string]interface{}{
		types.MailboxMetaProvider:     string(state.Provider),
		types.MailboxMetaEmailAddress: mailbox.Email,
		types.MailboxMetaDisplayName:  mailbox.Name,
		types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected),
		types.MailboxMetaGrantHash:    grantHash,
		types.MailboxMetaAuthorizedAt: authorizedAt,
	}

	_, err = s.connectionService.CreateConnection(ctx, dto.CreateConnectionRequest{
		Name:                mailbox.Email,
		ProviderType:        types.SecretProviderNylas,
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: grantID}},
		Metadata:            metadata,
	})
	if err != nil {
		return "", err
	}

	return types.MailboxConnected, nil
}

// nylasOAuthError: a refused code (expired or used) is the caller's to restart; anything else is Nylas unavailable.
func (s *mailboxService) nylasOAuthError(ctx context.Context, err error, unavailableHint string) error {
	s.logger.Error(ctx, "nylas mailbox authorization failed", "error", err)

	if ierr.IsValidation(err) {
		return ierr.NewError("mailbox authorization was rejected").
			WithHint("The sign-in expired or was already used; connect the mailbox again").
			Mark(ierr.ErrValidation)
	}

	return ierr.NewError("mailbox provider unavailable").WithHint(unavailableHint).Mark(ierr.ErrServiceUnavailable)
}
