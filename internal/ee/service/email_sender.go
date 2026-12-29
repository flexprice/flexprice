package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

type EmailSenderService interface {
	StartEmailSenderOAuth(ctx context.Context, req *dto.StartEmailSenderOAuthRequest) (*dto.StartEmailSenderOAuthResponse, error)
	CompleteEmailSenderOAuth(ctx context.Context, req *dto.CompleteEmailSenderOAuthRequest) (*dto.CompleteEmailSenderOAuthResponse, error)
	DeleteEmailSender(ctx context.Context, id string) error
}

type emailSenderService struct {
	mailboxes   *mailboxService
	connections ConnectionService
	config      *config.Configuration
	logger      *logger.Logger
	now         func() time.Time
}

func NewEmailSenderService(mailboxes MailboxService, connections ConnectionService, cfg *config.Configuration, log *logger.Logger) EmailSenderService {
	return &emailSenderService{mailboxes: mailboxes.(*mailboxService), connections: connections, config: cfg, logger: log, now: clock.Now}
}

func (s *emailSenderService) DeleteEmailSender(ctx context.Context, id string) error {
	return s.mailboxes.Delete(ctx, id)
}

type emailOAuthState struct {
	TenantID      string                `json:"t"`
	EnvironmentID string                `json:"e"`
	UserID        string                `json:"u"`
	Provider      types.MailboxProvider `json:"p"`
	IssuedAt      int64                 `json:"i"`
}

func (s *emailSenderService) StartEmailSenderOAuth(ctx context.Context, req *dto.StartEmailSenderOAuthRequest) (*dto.StartEmailSenderOAuthResponse, error) {
	cfg := s.config.Email.Nylas

	// Without the webhook secret no reply could be verified, so reminders' replies would never come back.
	if s.mailboxes.client == nil || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.WebhookSecret == "" || cfg.RedirectURL == "" {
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

	stateToken, err := s.signEmailOAuthState(emailOAuthState{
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

	return &dto.StartEmailSenderOAuthResponse{AuthorizationURL: s.mailboxes.client.AuthorizationURL(query)}, nil
}

func (s *emailSenderService) signEmailOAuthState(state emailOAuthState) (string, error) {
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

func (s *emailSenderService) readEmailOAuthState(token string) (emailOAuthState, error) {
	var state emailOAuthState

	// Without a secret any caller could sign a state with the empty key; refuse rather than verify against it.
	if s.config.Email.Nylas.ClientSecret == "" {
		return state, fmt.Errorf("mailbox authorization is not configured")
	}

	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return state, fmt.Errorf("invalid state")
	}

	mac := hmac.New(sha256.New, []byte(s.config.Email.Nylas.ClientSecret))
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

	if state.Provider.Validate() != nil {
		return state, fmt.Errorf("invalid state provider")
	}

	return state, nil
}

func (s *emailSenderService) CompleteEmailSenderOAuth(ctx context.Context, req *dto.CompleteEmailSenderOAuthRequest) (*dto.CompleteEmailSenderOAuthResponse, error) {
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

func (s *emailSenderService) connectEmailSender(ctx context.Context, code string, state emailOAuthState) (types.MailboxConnectResult, error) {
	client, err := s.mailboxes.Client()
	if err != nil {
		return "", err
	}

	// Taken before the exchange, so a grant deleted or expired once it was issued is newer than its authorization.
	authorizedAt := s.now().UTC().Format(time.RFC3339)

	grantID, err := client.ExchangeCode(ctx, s.config.Email.Nylas.ClientID, code, s.config.Email.Nylas.RedirectURL)
	if err != nil {
		return "", s.nylasOAuthError(ctx, err, "Could not complete mailbox authorization; try again shortly")
	}

	// The grant is read at Nylas after the grant lock is taken, so one revoked meanwhile fails instead of being stored.
	var result types.MailboxConnectResult

	err = s.mailboxes.db.WithTx(ctx, func(txCtx context.Context) error {
		lock := postgres.LockRequest{Key: grantLockKeyPrefix + s.mailboxes.encryption.Hash(grantID), Timeout: lo.ToPtr(MailboxLockWait)}
		if err := s.mailboxes.db.LockWithWait(txCtx, lock); err != nil {
			return ierr.WithError(err).WithHint("The mailbox is being updated; try connecting it again").Mark(ierr.ErrServiceUnavailable)
		}

		result, err = s.storeEmailSender(txCtx, client, grantID, authorizedAt, state)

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
func (s *emailSenderService) revokeUnheldGrant(ctx context.Context, grantID string) {
	hash := s.mailboxes.encryption.Hash(grantID)

	client, err := s.mailboxes.Client()
	if err == nil {
		err = s.mailboxes.db.WithTx(ctx, func(txCtx context.Context) error {
			lock := postgres.LockRequest{Key: grantLockKeyPrefix + hash, Timeout: lo.ToPtr(MailboxLockWait)}
			if err := s.mailboxes.db.LockWithWait(txCtx, lock); err != nil {
				return err
			}

			return s.mailboxes.revokeGrantIfUnshared(txCtx, client, "", grantID, hash)
		})
	}

	if err != nil {
		s.logger.Error(ctx, "failed to revoke an unstored Nylas grant", "error", err)
	}
}

// storeEmailSender stamps authorizedAt, read before the code exchange, on every authorization, the same grant's
// included, so an expiry or deletion Nylas raised before it is ignored and any raised after it is not.
func (s *emailSenderService) storeEmailSender(ctx context.Context, client nylas.Client, grantID, authorizedAt string, state emailOAuthState) (types.MailboxConnectResult, error) {
	mailbox, err := client.GetGrant(ctx, grantID)
	if err != nil {
		return "", s.nylasOAuthError(ctx, err, "Could not read the connected mailbox; try connecting it again")
	}

	// Read from the database, not the cached published list, so a mailbox marked for reauthorization is seen.
	existing, err := s.mailboxes.connections.List(ctx, types.NewNoLimitConnectionFilter())
	if err != nil {
		return "", err
	}

	grantHash := s.mailboxes.encryption.Hash(grantID)

	for _, conn := range existing {
		if conn.ProviderType != types.SecretProviderNylas || !strings.EqualFold(utils.MapString(conn.Metadata, "email_address"), mailbox.Email) {
			continue
		}

		// A removal under way would revoke the grant this reconnect stores, so the reconnect waits for it to finish.
		if conn.MailboxStatus() == types.MailboxStatusDisconnected {
			return "", ierr.NewError("email sender is being removed").
				WithHint("This mailbox is being disconnected. Finish removing it, then connect it again").
				Mark(ierr.ErrVersionConflict)
		}

		// Nylas keeps the grant ID when an expired grant is reauthorized and issues a new one after a delete, so a
		// different grant replaces the stored one even while the mailbox still reads as connected.
		if conn.MailboxStatus() == types.MailboxStatusConnected && utils.MapString(conn.Metadata, "grant_hash") == grantHash {
			if err := s.mailboxes.patchMetadata(ctx, conn, map[string]interface{}{types.MailboxMetaAuthorizedAt: authorizedAt}, nil); err != nil {
				return "", err
			}

			return types.MailboxAlreadyConnected, nil
		}

		encrypted, err := s.mailboxes.encryption.Encrypt(grantID)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Could not store the mailbox grant").Mark(ierr.ErrInternal)
		}

		secret := conn.EncryptedSecretData
		secret.Nylas = &types.NylasConnectionMetadata{GrantID: encrypted}

		patch := map[string]interface{}{
			"grant_hash":                  grantHash,
			types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected),
			types.MailboxMetaAuthorizedAt: authorizedAt,
		}
		if err := s.mailboxes.patchMetadata(ctx, conn, patch, &secret); err != nil {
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
		types.MailboxMetaAuthorizedAt: authorizedAt,
	}

	_, err = s.connections.CreateConnection(ctx, dto.CreateConnectionRequest{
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
func (s *emailSenderService) nylasOAuthError(ctx context.Context, err error, unavailableHint string) error {
	s.logger.Error(ctx, "nylas mailbox authorization failed", "error", err)

	if ierr.IsValidation(err) {
		return ierr.NewError("mailbox authorization was rejected").
			WithHint("The sign-in expired or was already used; connect the mailbox again").
			Mark(ierr.ErrValidation)
	}

	return ierr.NewError("mailbox provider unavailable").WithHint(unavailableHint).Mark(ierr.ErrServiceUnavailable)
}
