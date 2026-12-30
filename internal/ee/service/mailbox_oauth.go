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

	// The webhook secret is required too: without it no reply notification can be verified, so a mailbox would
	// send reminders whose replies never come back. The API key completes the code exchange.
	if s.client == nil || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.WebhookSecret == "" || cfg.RedirectURL == "" {
		return nil, ierr.NewError("Nylas OAuth is not configured").
			WithHint("Configure the Nylas API key, client ID, client secret, webhook secret and redirect URL").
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

	// The redirect URL was checked for https once, when the Nylas client was built (nylas.NewClient).
	query := url.Values{
		"client_id":     {cfg.ClientID},
		"redirect_uri":  {cfg.RedirectURL},
		"response_type": {"code"},
		"provider":      {string(req.Provider)},
		"state":         {stateToken},
	}

	return &dto.StartMailboxOAuthResponse{AuthorizationURL: s.client.AuthorizationURL(query)}, nil
}

// signOAuthState signs the state with the Nylas client secret, so the console cannot alter it in transit.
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

// CompleteOAuth connects the mailbox of an authorization the calling user started in this environment.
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

	result, err := s.connectGrant(ctx, req.Code, state)
	if err != nil {
		return nil, err
	}

	return &dto.CompleteMailboxOAuthResponse{Result: result}, nil
}

// connectGrant exchanges the code and stores the mailbox, reporting connected or already_connected.
func (s *mailboxService) connectGrant(ctx context.Context, code string, state mailboxOAuthState) (types.MailboxConnectResult, error) {
	client, err := s.nylasClient()
	if err != nil {
		return "", err
	}

	grantID, err := client.ExchangeCode(ctx, s.config.Email.Nylas.ClientID, code, s.config.Email.Nylas.RedirectURL)
	if err != nil {
		return "", s.nylasOAuthError(ctx, err, "Could not complete mailbox authorization; try again shortly")
	}

	// Stored under the grant's lock, which removing a mailbox holds while it revokes: the grant is read at Nylas
	// after the lock is taken, so one revoked meanwhile fails here instead of being stored on a live mailbox.
	var result types.MailboxConnectResult

	err = s.db.WithTx(ctx, func(txCtx context.Context) error {
		lock := postgres.LockRequest{Key: grantLockKeyPrefix + s.encryption.Hash(grantID), Timeout: lo.ToPtr(grantLockWait)}
		if err := s.db.LockWithWait(txCtx, lock); err != nil {
			return ierr.WithError(err).WithHint("The mailbox is being updated; try connecting it again").Mark(ierr.ErrServiceUnavailable)
		}

		result, err = s.storeGrant(txCtx, client, grantID, state)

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

// revokeUnheldGrant revokes a grant that could not be stored, unless a mailbox in any environment holds it. Best
// effort: reconnecting the mailbox gets the same grant back and stores it.
func (s *mailboxService) revokeUnheldGrant(ctx context.Context, grantID string) {
	hash := s.encryption.Hash(grantID)

	client, err := s.nylasClient()
	if err == nil {
		err = s.db.WithTx(ctx, func(txCtx context.Context) error {
			lock := postgres.LockRequest{Key: grantLockKeyPrefix + hash, Timeout: lo.ToPtr(grantLockWait)}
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

// storeGrant stores the mailbox for a newly authorized grant, reconnecting the one already stored for it.
func (s *mailboxService) storeGrant(ctx context.Context, client nylas.Client, grantID string, state mailboxOAuthState) (types.MailboxConnectResult, error) {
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
		if conn.ProviderType != types.SecretProviderNylas || !strings.EqualFold(utils.MapString(conn.Metadata, "email_address"), mailbox.Email) {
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
		if conn.MailboxStatus() == types.MailboxStatusConnected && utils.MapString(conn.Metadata, "grant_hash") == grantHash {
			return types.MailboxAlreadyConnected, nil
		}

		// Reconnecting a mailbox whose grant expired keeps its threads.
		encrypted, err := s.encryption.Encrypt(grantID)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Could not store the mailbox grant").Mark(ierr.ErrInternal)
		}

		secret := conn.EncryptedSecretData
		secret.Nylas = &types.NylasConnectionMetadata{GrantID: encrypted}

		patch := map[string]interface{}{
			"grant_hash":                  grantHash,
			types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected),
		}
		if err := s.patchMetadata(ctx, conn, patch, &secret); err != nil {
			return "", err
		}

		return types.MailboxConnected, nil
	}

	metadata := map[string]interface{}{
		"provider":                    string(state.Provider),
		"email_address":               mailbox.Email,
		"display_name":                mailbox.Name,
		types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected),
		"grant_hash":                  grantHash,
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

// nylasOAuthError replaces a Nylas failure during connection with one classification and hint: a code Nylas refused
// (expired or already used) is the caller's to restart, anything else is Nylas being unavailable.
func (s *mailboxService) nylasOAuthError(ctx context.Context, err error, unavailableHint string) error {
	s.logger.Error(ctx, "nylas mailbox authorization failed", "error", err)

	if ierr.IsValidation(err) {
		return ierr.NewError("mailbox authorization was rejected").
			WithHint("The sign-in expired or was already used; connect the mailbox again").
			Mark(ierr.ErrValidation)
	}

	return ierr.NewError("mailbox provider unavailable").WithHint(unavailableHint).Mark(ierr.ErrServiceUnavailable)
}
