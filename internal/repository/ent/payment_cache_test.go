package ent

import (
	"context"
	stdsql "database/sql"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	entgen "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/payment"
	domainPayment "github.com/flexprice/flexprice/internal/domain/payment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type paymentRowScanner struct {
	id     string
	status types.PaymentStatus
	read   bool
}

func (s *paymentRowScanner) Close() error                               { return nil }
func (s *paymentRowScanner) ColumnTypes() ([]*stdsql.ColumnType, error) { return nil, nil }
func (s *paymentRowScanner) Columns() ([]string, error) {
	return []string{payment.FieldID, payment.FieldPaymentStatus}, nil
}
func (s *paymentRowScanner) Err() error          { return nil }
func (s *paymentRowScanner) NextResultSet() bool { return false }
func (s *paymentRowScanner) Next() bool {
	if s.read || s.id == "" {
		return false
	}
	s.read = true
	return true
}
func (s *paymentRowScanner) Scan(dest ...any) error {
	*dest[0].(*stdsql.NullString) = stdsql.NullString{String: s.id, Valid: true}
	*dest[1].(*stdsql.NullString) = stdsql.NullString{String: string(s.status), Valid: true}
	return nil
}

type paymentStubDriver struct {
	paymentID     string
	paymentStatus types.PaymentStatus
	queries       int
}

func (d *paymentStubDriver) Exec(context.Context, string, any, any) error { return errStubDB }
func (d *paymentStubDriver) Query(_ context.Context, query string, _, v any) error {
	d.queries++
	rows, ok := v.(*entsql.Rows)
	if !ok {
		return errStubDB
	}
	if strings.Contains(query, `FROM "payments"`) && !strings.HasPrefix(query, "UPDATE") {
		rows.ColumnScanner = &paymentRowScanner{id: d.paymentID, status: d.paymentStatus}
		return nil
	}
	rows.ColumnScanner = &paymentRowScanner{}
	return nil
}
func (d *paymentStubDriver) Tx(context.Context) (dialect.Tx, error) { return nil, errStubDB }
func (d *paymentStubDriver) Close() error                           { return nil }
func (d *paymentStubDriver) Dialect() string                        { return dialect.Postgres }

func newPaymentCacheTestRepo(drv dialect.Driver) (*paymentRepository, context.Context) {
	repo := &paymentRepository{
		client:     &stubClient{ent: entgen.NewClient(entgen.Driver(drv))},
		log:        logger.NewNoopLogger(),
		redisCache: newFakeRedisCache(),
	}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1")
	return repo, ctx
}

func TestPaymentRepository_GetCacheBypass(t *testing.T) {
	tests := []struct {
		name            string
		seedStatus      types.PaymentStatus
		wrapCtx         func(context.Context) context.Context
		wantStatus      types.PaymentStatus
		wantQueried     bool
		wantCacheStatus types.PaymentStatus
	}{
		{
			name:            "outside tx returns cached payment",
			seedStatus:      types.PaymentStatusInitiated,
			wantStatus:      types.PaymentStatusInitiated,
			wantCacheStatus: types.PaymentStatusInitiated,
		},
		{
			name:            "outside tx cache miss populates cache",
			wantStatus:      types.PaymentStatusPending,
			wantQueried:     true,
			wantCacheStatus: types.PaymentStatusPending,
		},
		{
			name:            "inside tx bypasses cache without writing",
			seedStatus:      types.PaymentStatusInitiated,
			wrapCtx:         func(ctx context.Context) context.Context { return context.WithValue(ctx, txFlagKey{}, true) },
			wantStatus:      types.PaymentStatusPending,
			wantQueried:     true,
			wantCacheStatus: types.PaymentStatusInitiated,
		},
		{
			name:        "force writer cache miss does not populate cache",
			wrapCtx:     types.WithForceWriter,
			wantStatus:  types.PaymentStatusPending,
			wantQueried: true,
		},
		{
			name:            "force writer ignores stale cache without overwriting",
			seedStatus:      types.PaymentStatusInitiated,
			wrapCtx:         types.WithForceWriter,
			wantStatus:      types.PaymentStatusPending,
			wantQueried:     true,
			wantCacheStatus: types.PaymentStatusInitiated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drv := &paymentStubDriver{paymentID: "pay_1", paymentStatus: types.PaymentStatusPending}
			repo, ctx := newPaymentCacheTestRepo(drv)
			if tt.seedStatus != "" {
				repo.SetCache(ctx, &domainPayment.Payment{ID: "pay_1", PaymentStatus: tt.seedStatus})
			}

			callCtx := ctx
			if tt.wrapCtx != nil {
				callCtx = tt.wrapCtx(ctx)
			}

			got, err := repo.Get(callCtx, "pay_1")
			require.NoError(t, err)
			require.Equal(t, tt.wantStatus, got.PaymentStatus)
			require.Equal(t, tt.wantQueried, drv.queries > 0)

			cached := repo.GetCache(ctx, "pay_1")
			if tt.wantCacheStatus == "" {
				require.Nil(t, cached)
			} else {
				require.NotNil(t, cached)
				require.Equal(t, tt.wantCacheStatus, cached.PaymentStatus)
			}
		})
	}
}

func TestPaymentRepository_ConflictEvictsCache(t *testing.T) {
	tests := []struct {
		name    string
		wrapCtx func(context.Context) context.Context
		run     func(context.Context, *paymentRepository) error
	}{
		{
			name: "UpdateWithExpectedStatus evicts stale cache",
			run: func(ctx context.Context, repo *paymentRepository) error {
				return repo.UpdateWithExpectedStatus(ctx, &domainPayment.Payment{
					ID:            "pay_1",
					PaymentStatus: types.PaymentStatusSucceeded,
					BaseModel:     types.BaseModel{TenantID: "tenant_1"},
				}, types.PaymentStatusInitiated)
			},
		},
		{
			name: "DeleteWithExpectedStatus evicts stale cache",
			run: func(ctx context.Context, repo *paymentRepository) error {
				return repo.DeleteWithExpectedStatus(ctx, "pay_1", types.PaymentStatusInitiated)
			},
		},
		{
			name:    "conflict inside tx evicts cache immediately",
			wrapCtx: types.WithPostCommitHooks,
			run: func(ctx context.Context, repo *paymentRepository) error {
				return repo.UpdateWithExpectedStatus(ctx, &domainPayment.Payment{
					ID:            "pay_1",
					PaymentStatus: types.PaymentStatusSucceeded,
					BaseModel:     types.BaseModel{TenantID: "tenant_1"},
				}, types.PaymentStatusInitiated)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, ctx := newPaymentCacheTestRepo(&paymentStubDriver{})
			repo.SetCache(ctx, &domainPayment.Payment{ID: "pay_1", PaymentStatus: types.PaymentStatusInitiated})
			require.NotNil(t, repo.GetCache(ctx, "pay_1"))

			callCtx := ctx
			if tt.wrapCtx != nil {
				callCtx = tt.wrapCtx(ctx)
			}

			err := tt.run(callCtx, repo)
			require.Error(t, err)
			require.True(t, ierr.IsVersionConflict(err), "expected version conflict, got: %v", err)
			require.Nil(t, repo.GetCache(ctx, "pay_1"))
		})
	}
}

func TestPaymentRepository_InvalidateCacheAfterCommit(t *testing.T) {
	tests := []struct {
		name            string
		inTx            bool
		finish          func(context.Context)
		wantCachedAfter bool
	}{
		{name: "no transaction deletes immediately"},
		{name: "commit deletes after commit", inTx: true, finish: types.RunPostCommitHooks},
		{name: "rollback keeps the payment cached", inTx: true, finish: types.DiscardPostCommitHooks, wantCachedAfter: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, ctx := newPaymentCacheTestRepo(&paymentStubDriver{})
			if tt.inTx {
				ctx = types.WithPostCommitHooks(ctx)
			}
			repo.SetCache(ctx, &domainPayment.Payment{ID: "pay_1", PaymentStatus: types.PaymentStatusPending})

			repo.invalidateCache(ctx, "pay_1")

			require.Equal(t, tt.inTx, repo.GetCache(ctx, "pay_1") != nil, "before the transaction ends")
			if tt.finish != nil {
				tt.finish(ctx)
			}
			require.Equal(t, tt.wantCachedAfter, repo.GetCache(ctx, "pay_1") != nil, "after the transaction ends")
		})
	}
}
