package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/email"
	"github.com/flexprice/flexprice/internal/email/local"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

func TestTakeTurns(t *testing.T) {
	queue := func(ids ...string) []*emaillog.EmailLog {
		return lo.Map(ids, func(id string, _ int) *emaillog.EmailLog { return &emaillog.EmailLog{ID: id} })
	}
	ids := func(es []*emaillog.EmailLog) []string {
		return lo.Map(es, func(e *emaillog.EmailLog, _ int) string { return e.ID })
	}
	big, small := queue("a1", "a2", "a3", "a4"), queue("b1")

	assert.Equal(t, []string{"a1", "b1", "a2", "a3", "a4"}, ids(takeTurns([][]*emaillog.EmailLog{big, small}, 10)),
		"a large backlog does not hold up another environment")
	assert.Equal(t, []string{"a1", "b1", "a2"}, ids(takeTurns([][]*emaillog.EmailLog{big, small}, 3)))
	assert.Empty(t, takeTurns(nil, 10))
}

func TestClassifyDelivery(t *testing.T) {
	pdfUnavailable := ierr.WithError(errAttachmentUnavailable).Mark(ierr.ErrServiceUnavailable)

	for name, tc := range map[string]struct {
		err  error
		want deliveryOutcome
	}{
		"sent":                   {nil, deliverySent},
		"rejected":               {ierr.NewError("bad address").Mark(ierr.ErrValidation), deliveryFailed},
		"attachment unavailable": {pdfUnavailable, deliveryDeferred},
		"mailbox backing off":    {errMailboxBackoff, deliveryDeferred},
		"mailbox changed":        {errMailboxChanged, deliveryDeferred},
		"rate limited":           {ierr.NewError("429").Mark(ierr.ErrTooManyRequests), deliveryRateLimited},
		"provider down":          {ierr.NewError("503").Mark(ierr.ErrServiceUnavailable), deliveryProviderDown},
		"other":                  {errors.New("db timeout"), deliveryDeferred},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, classifyDelivery(tc.err))
		})
	}
}

func TestMailboxRetryDelay(t *testing.T) {
	asked := ierr.WithError(errors.New("429")).Mark(ierr.ErrServiceUnavailable)
	assert.Equal(t, 30*time.Second, mailboxRetryDelay(asked, 1), "no Retry-After: first backoff step")
	assert.Equal(t, 2*time.Minute, mailboxRetryDelay(asked, 3))
	assert.Equal(t, 30*time.Minute, mailboxRetryDelay(asked, 20), "capped")

	now := time.Now().UTC()
	e := &emaillog.EmailLog{NextAttemptAt: lo.ToPtr(now.Add(time.Minute))}
	assert.True(t, mailboxBackingOff(e))
	e.NextAttemptAt = lo.ToPtr(now.Add(-time.Minute))
	assert.False(t, mailboxBackingOff(e))
	assert.False(t, mailboxBackingOff(&emaillog.EmailLog{Metadata: types.Metadata{}}))
}

func TestApplyDeliveryEvent(t *testing.T) {
	at := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	logWith := func(status types.EmailDeliveryStatus, messageID *string) *emaillog.EmailLog {
		return &emaillog.EmailLog{ID: "email_1", DeliveryStatus: status, ProviderMessageID: messageID, Metadata: types.Metadata{}}
	}
	event := func(status types.EmailDeliveryStatus, messageID string) email.DeliveryEvent {
		return email.DeliveryEvent{ProviderMessageID: messageID, Status: status, OccurredAt: at}
	}

	t.Run("delivered moves forward and records the time", func(t *testing.T) {
		got := applyDeliveryEvent(logWith(types.EmailDeliveryStatusSent, lo.ToPtr("msg_1")), event(types.EmailDeliveryStatusDelivered, "msg_1"))
		require.NotNil(t, got)
		assert.Equal(t, types.EmailDeliveryStatusDelivered, got.DeliveryStatus)
		assert.Equal(t, at, lo.FromPtr(got.DeliveredAt))
	})

	t.Run("an event before the send is recorded keeps the message id", func(t *testing.T) {
		got := applyDeliveryEvent(logWith(types.EmailDeliveryStatusQueued, nil), event(types.EmailDeliveryStatusSent, "msg_1"))
		require.NotNil(t, got)
		assert.Equal(t, "msg_1", lo.FromPtr(got.ProviderMessageID))
		assert.Equal(t, at, lo.FromPtr(got.SentAt))
	})

	t.Run("bounce keeps the provider reason", func(t *testing.T) {
		ev := event(types.EmailDeliveryStatusBounced, "msg_1")
		ev.Reason = "550 mailbox unavailable"
		got := applyDeliveryEvent(logWith(types.EmailDeliveryStatusSent, lo.ToPtr("msg_1")), ev)
		require.NotNil(t, got)
		assert.Equal(t, "550 mailbox unavailable", lo.FromPtr(got.StatusReason))
	})

	t.Run("a stale event changes nothing", func(t *testing.T) {
		assert.Nil(t, applyDeliveryEvent(logWith(types.EmailDeliveryStatusDelivered, lo.ToPtr("msg_1")), event(types.EmailDeliveryStatusSent, "msg_1")))
	})

	t.Run("a bounce from before delivery changes nothing", func(t *testing.T) {
		delivered := logWith(types.EmailDeliveryStatusDelivered, lo.ToPtr("msg_1"))
		delivered.DeliveredAt = lo.ToPtr(at.Add(time.Minute))
		assert.Nil(t, applyDeliveryEvent(delivered, event(types.EmailDeliveryStatusBounced, "msg_1")))
	})

	t.Run("an event for another message changes nothing", func(t *testing.T) {
		assert.Nil(t, applyDeliveryEvent(logWith(types.EmailDeliveryStatusSent, lo.ToPtr("msg_1")), event(types.EmailDeliveryStatusDelivered, "msg_2")))
	})
}

type AutoInvoiceEmailSuite struct {
	testutil.BaseServiceTestSuite
	svc EmailNotificationService
}

func TestAutoInvoiceEmail(t *testing.T) {
	suite.Run(t, new(AutoInvoiceEmailSuite))
}

func (s *AutoInvoiceEmailSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	ctx := s.GetContext()
	stores := s.GetStores()
	cfg := s.GetConfig()
	cfg.Email.Enabled = true
	cfg.Email.Provider = string(types.EmailProviderLocal)

	s.svc = NewEmailNotificationService(ServiceParams{
		Logger:        s.GetLogger(),
		Config:        cfg,
		DB:            s.GetDB(),
		TenantRepo:    stores.TenantRepo,
		CustomerRepo:  stores.CustomerRepo,
		InvoiceRepo:   stores.InvoiceRepo,
		SettingsRepo:  stores.SettingsRepo,
		EmailLogRepo:  stores.EmailLogRepo,
		EmailProvider: local.New(s.GetLogger()),
	})

	s.Require().NoError(stores.TenantRepo.Create(ctx, &tenant.Tenant{
		ID: types.GetTenantID(ctx), Name: "Acme", BillingDetails: tenant.TenantBillingDetails{Email: "billing@acme.test"},
	}))
}

func (s *AutoInvoiceEmailSuite) enableAutoSend() {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix("setting"),
		Key:           types.SettingKeyEmailNotificationConfig,
		Value:         map[string]interface{}{"enabled": true, "auto_send": map[string]interface{}{"enabled": true, "entities": []string{"invoice"}}},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
}

func (s *AutoInvoiceEmailSuite) finalizedInvoice(customerEmail string, total int64) *invoice.Invoice {
	ctx := s.GetContext()
	cust := &customer.Customer{ID: types.GenerateUUIDWithPrefix("cust"), Email: customerEmail, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	inv := &invoice.Invoice{
		ID: types.GenerateUUIDWithPrefix("inv"), CustomerID: cust.ID, InvoiceStatus: types.InvoiceStatusFinalized,
		Total: decimal.NewFromInt(total), Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))
	return inv
}

func (s *AutoInvoiceEmailSuite) emailsFor(invoiceID string) []*emaillog.EmailLog {
	filter := types.NewEmailLogFilter()
	filter.EntityIDs = []string{invoiceID}
	logs, err := s.GetStores().EmailLogRepo.List(s.GetContext(), filter)
	s.Require().NoError(err)
	return logs
}

func (s *AutoInvoiceEmailSuite) TestSkipsWhenAutoSendIsOff() {
	inv := s.finalizedInvoice("ap@customer.test", 100)
	s.Require().NoError(s.svc.SendAutoInvoiceEmail(s.GetContext(), inv.ID))
	s.Empty(s.emailsFor(inv.ID))
}

func (s *AutoInvoiceEmailSuite) TestNoReplyToRecordsNothing() {
	s.enableAutoSend()
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().TenantRepo.Update(ctx, &tenant.Tenant{ID: types.GetTenantID(ctx), Name: "Acme"}))

	inv := s.finalizedInvoice("", 0)
	s.Require().NoError(s.svc.SendAutoInvoiceEmail(ctx, inv.ID))
	s.Empty(s.emailsFor(inv.ID))
}

func (s *AutoInvoiceEmailSuite) TestRecordsSkipReasons() {
	s.enableAutoSend()
	tests := []struct {
		name   string
		email  string
		total  int64
		reason string
	}{
		{name: "customer has no email", total: 100, reason: "Customer has no email address"},
		{name: "zero total", email: "ap@customer.test", reason: "Invoice total is zero"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			inv := s.finalizedInvoice(tt.email, tt.total)
			s.Require().NoError(s.svc.SendAutoInvoiceEmail(s.GetContext(), inv.ID))
			s.Require().NoError(s.svc.SendAutoInvoiceEmail(s.GetContext(), inv.ID), "a redelivered event is a no-op")

			logs := s.emailsFor(inv.ID)
			s.Require().Len(logs, 1)
			s.Equal(types.EmailDeliveryStatusSkipped, logs[0].DeliveryStatus)
			s.Equal(types.EmailTriggerAuto, logs[0].Trigger)
			s.Equal(tt.reason, lo.FromPtr(logs[0].StatusReason))
		})
	}
}

func TestMailboxFailureMarks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	_, rateLimited := client.Send(context.Background(), "g", email.OutboundEmail{To: []string{"a@b.c"}, Text: "x"}, "")
	require.True(t, nylas.IsRateLimited(rateLimited))

	cur := &emaillog.EmailLog{Metadata: types.Metadata{types.EmailMetaSendAttempt: "2", types.EmailMetaKeyFirstUsed: time.Now().UTC().Format(time.RFC3339)}}
	marks, retryAt := mailboxFailureMarks(cur, rateLimited)
	assert.Equal(t, "3", marks[types.EmailMetaSendAttempt], "a 429 sent nothing: the next attempt gets a new key")
	require.NotNil(t, retryAt)
	assert.WithinDuration(t, time.Now().Add(2*time.Hour), *retryAt, time.Minute, "Nylas's full Retry-After, not capped")
	after429 := &emaillog.EmailLog{Metadata: lo.Assign(types.Metadata{}, cur.Metadata, marks)}
	assert.False(t, mailboxMayHaveSent(after429), "a 429 clears the key stamp")

	marks, retryAt = mailboxFailureMarks(cur, errors.New("connection reset"))
	assert.Empty(t, marks)
	assert.Nil(t, retryAt, "the email is retried under the same key, without a wait")
	afterReset := &emaillog.EmailLog{Metadata: lo.Assign(types.Metadata{}, cur.Metadata, marks)}
	assert.True(t, mailboxMayHaveSent(afterReset), "any other failure keeps the stamp: the email may have gone")
}

func TestMailboxKeyExpired(t *testing.T) {
	at := func(d time.Duration) *emaillog.EmailLog {
		return &emaillog.EmailLog{Metadata: types.Metadata{types.EmailMetaKeyFirstUsed: time.Now().Add(-d).UTC().Format(time.RFC3339)}}
	}
	assert.False(t, mailboxKeyExpired(at(10*time.Minute)), "Nylas still deduplicates the key")
	assert.True(t, mailboxKeyExpired(at(55*time.Minute)), "too close to Nylas forgetting the key")
	assert.False(t, mailboxKeyExpired(&emaillog.EmailLog{Metadata: types.Metadata{types.EmailMetaKeyFirstUsed: ""}}), "a new key after a 429")
}

// directionLogs stores an outbound reminder and an inbound customer message of one invoice, both queued with an
// idempotency key, so only direction tells them apart.
func directionLogs(ctx context.Context, t *testing.T, logs emaillog.Repository) {
	t.Helper()
	for _, d := range []types.EmailDirection{types.EmailDirectionOutbound, types.EmailDirectionInbound} {
		require.NoError(t, logs.Create(ctx, &emaillog.EmailLog{
			ID: "elog_" + string(d), EnvironmentID: types.GetEnvironmentID(ctx), EntityType: types.SystemEntityTypeInvoice,
			EntityID: "inv_dir", CustomerID: "cust_1", TemplateKey: types.EmailTemplateInvoicePaymentReminder, Trigger: types.EmailTriggerManual,
			FromAddress: "ar@flex.test", ReplyTo: "ar@flex.test", ToAddresses: []string{"ap@acme.test"}, Subject: "Invoice",
			Provider: types.EmailProviderLocal, DeliveryStatus: types.EmailDeliveryStatusQueued, Direction: d,
			IdempotencyKey: lo.ToPtr("key_" + string(d)), Metadata: types.Metadata{}, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
}

// The email log API lists sent emails unless asked for the received ones, so customer messages stored with the
// dunning threads never show up as emails Flexprice sent.
func TestListEmailsShowsOneDirectionOutboundByDefault(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_dir"), "env_dir")
	logs := testutil.NewInMemoryEmailLogStore()
	directionLogs(ctx, t, logs)
	svc := &emailNotificationService{ServiceParams: ServiceParams{EmailLogRepo: logs}}

	for _, tc := range []struct {
		direction types.EmailDirection
		want      string
	}{{"", "elog_outbound"}, {types.EmailDirectionOutbound, "elog_outbound"}, {types.EmailDirectionInbound, "elog_inbound"}} {
		filter := types.NewEmailLogFilter()
		filter.Direction = tc.direction
		got, err := svc.ListEmails(ctx, filter)
		require.NoError(t, err)
		require.Len(t, got.Items, 1, "direction %q", tc.direction)
		require.Equal(t, tc.want, got.Items[0].ID)
		require.Equal(t, 1, got.Pagination.Total)
	}

	filter := types.NewEmailLogFilter()
	filter.Direction = "sideways"
	_, err := svc.ListEmails(ctx, filter)
	require.True(t, ierr.IsValidation(err), "an unknown direction is refused: %v", err)
}

// The dispatcher and idempotent replays only ever see emails Flexprice sends, never a stored customer message.
func TestDispatcherIgnoresInboundEmails(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_dir"), "env_dir")
	logs := testutil.NewInMemoryEmailLogStore()
	directionLogs(ctx, t, logs)

	queued, err := logs.ListQueued(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []string{"elog_outbound"}, lo.Map(queued, func(e *emaillog.EmailLog, _ int) string { return e.ID }))
	_, err = logs.GetByIdempotencyKey(ctx, "key_inbound")
	require.True(t, ierr.IsNotFound(err), "an inbound row is never replayed: %v", err)
	envs, err := logs.ListEnvironmentsWithQueuedEmails(ctx)
	require.NoError(t, err)
	require.Len(t, envs, 1)
}

// Console replies share the email idempotency key space with invoice emails, whose keys clients choose: a reply is
// never replayed as an invoice email (the collections side is TestEmailIdempotencyKeysAreNotSharedAcrossEmailKinds).
func TestInvoiceEmailReplayIgnoresAConsoleReplyUnderTheKey(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_key"), "env_key")
	logs := testutil.NewInMemoryEmailLogStore()
	key := "client-key"
	require.NoError(t, logs.Create(ctx, &emaillog.EmailLog{
		ID: "elog_reply", EnvironmentID: "env_key", EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_1",
		TemplateKey: types.EmailTemplateDunningReply, Provider: types.EmailProviderNylas, DeliveryStatus: types.EmailDeliveryStatusSent,
		IdempotencyKey: &key, Metadata: types.Metadata{}, BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	svc := &emailNotificationService{ServiceParams: ServiceParams{EmailLogRepo: logs}}

	_, err := svc.findInvoiceEmailReplay(ctx, "inv_1", &key)
	require.True(t, ierr.IsValidation(err), "a reply is not replayed as an invoice email: %v", err)
}
