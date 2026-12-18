package ent

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	domainsb "github.com/flexprice/flexprice/internal/domain/selfbilling"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type selfBillingTestInvoice struct {
	tenantID    string
	status      types.InvoiceStatus
	currency    string
	finalizedAt time.Time
	total       int64
	discount    *int64
}

func createSelfBillingTestInvoice(t *testing.T, client postgres.IClient, in selfBillingTestInvoice) {
	t.Helper()

	ctx := types.SetTenantID(context.Background(), in.tenantID)
	base := types.GetDefaultBaseModel(ctx)

	create := client.Writer(ctx).Invoice.Create().
		SetID(types.GenerateUUIDWithPrefix("inv")).
		SetTenantID(in.tenantID).
		SetEnvironmentID("env_1").
		SetCustomerID("cust_1").
		SetInvoiceType(types.InvoiceTypeOneOff).
		SetInvoiceStatus(in.status).
		SetPaymentStatus(types.PaymentStatusPending).
		SetCurrency(in.currency).
		SetAmountDue(decimal.NewFromInt(in.total)).
		SetAmountPaid(decimal.Zero).
		SetAmountRemaining(decimal.NewFromInt(in.total)).
		SetSubtotal(decimal.NewFromInt(in.total)).
		SetTotal(decimal.NewFromInt(in.total)).
		SetFinalizedAt(in.finalizedAt).
		SetCreatedBy(base.CreatedBy).
		SetUpdatedBy(base.UpdatedBy)
	if in.discount != nil {
		create.SetTotalDiscount(decimal.NewFromInt(*in.discount))
	}

	_, err := create.Save(ctx)
	require.NoError(t, err)
}

func TestSelfBillingRepository_SumInvoicesByTenantHour(t *testing.T) {
	client := newRealPostgresTestClient(t)
	log, err := logger.NewLogger(&config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	})
	require.NoError(t, err)
	repo := NewSelfBillingRepository(client, log)

	// Unique tenants keep rows from other runs on the shared test database out of the assertions.
	tenantA := types.GenerateUUIDWithPrefix("tenant")
	tenantB := types.GenerateUUIDWithPrefix("tenant")
	hour := time.Date(2001, 3, 4, 10, 0, 0, 0, time.UTC)

	invoices := []selfBillingTestInvoice{
		{types.GenerateUUIDWithPrefix("tenant"), types.InvoiceStatusFinalized, "usd", hour, 999, nil},
		{tenantA, types.InvoiceStatusFinalized, "usd", hour.Add(5 * time.Minute), 100, lo.ToPtr(int64(10))},
		{tenantA, types.InvoiceStatusFinalized, "usd", hour.Add(50 * time.Minute), 50, nil},
		{tenantA, types.InvoiceStatusFinalized, "eur", hour.Add(time.Minute), 7, nil},
		{tenantA, types.InvoiceStatusDraft, "usd", hour.Add(time.Minute), 1000, nil},
		{tenantA, types.InvoiceStatusFinalized, "usd", hour.Add(time.Hour), 1000, nil},
		{tenantB, types.InvoiceStatusFinalized, "usd", hour.Add(-time.Minute), 1000, nil},
		{tenantB, types.InvoiceStatusFinalized, "usd", hour.Add(30 * time.Minute), 3, nil},
	}
	for _, in := range invoices {
		createSelfBillingTestInvoice(t, client, in)
	}

	rows, err := repo.SumInvoicesByTenantHour(context.Background(), hour, hour.Add(time.Hour), []string{tenantA, tenantB})
	require.NoError(t, err)

	byKey := lo.KeyBy(rows, func(r *domainsb.TenantHourInvoices) string {
		return r.TenantID + ":" + r.Currency
	})

	tests := []struct {
		name         string
		key          string
		wantCount    uint64
		wantTotal    int64
		wantDiscount int64
	}{
		{"same_hour_and_currency_summed", tenantA + ":usd", 2, 150, 10},
		{"currencies_kept_apart", tenantA + ":eur", 1, 7, 0},
		{"tenants_kept_apart", tenantB + ":usd", 1, 3, 0},
	}
	require.Len(t, rows, len(tests))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row, ok := byKey[tt.key]
			require.True(t, ok)
			assert.Equal(t, hour, row.Hour)
			assert.Equal(t, tt.wantCount, row.InvoiceCount)
			assert.True(t, decimal.NewFromInt(tt.wantTotal).Equal(row.Total), "total %s", row.Total)
			assert.True(t, decimal.NewFromInt(tt.wantDiscount).Equal(row.TotalDiscount), "discount %s", row.TotalDiscount)
		})
	}
}

func createSelfBillingTestEnvironment(t *testing.T, client postgres.IClient, tenantID string, envType types.EnvironmentType, status types.Status) string {
	t.Helper()

	ctx := types.SetTenantID(context.Background(), tenantID)
	base := types.GetDefaultBaseModel(ctx)
	id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENVIRONMENT)

	_, err := client.Writer(ctx).Environment.Create().
		SetID(id).
		SetTenantID(tenantID).
		SetName(envType.DisplayTitle()).
		SetType(string(envType)).
		SetStatus(string(status)).
		SetCreatedBy(base.CreatedBy).
		SetUpdatedBy(base.UpdatedBy).
		Save(ctx)
	require.NoError(t, err)
	return id
}

func TestSelfBillingRepository_ListEnvironmentTypes(t *testing.T) {
	client := newRealPostgresTestClient(t)
	log, err := logger.NewLogger(&config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	})
	require.NoError(t, err)
	repo := NewSelfBillingRepository(client, log)

	tenantA := types.GenerateUUIDWithPrefix("tenant")
	tenantB := types.GenerateUUIDWithPrefix("tenant")
	prodA := createSelfBillingTestEnvironment(t, client, tenantA, types.EnvironmentProduction, types.StatusPublished)
	sandboxA := createSelfBillingTestEnvironment(t, client, tenantA, types.EnvironmentDevelopment, types.StatusPublished)
	archivedB := createSelfBillingTestEnvironment(t, client, tenantB, types.EnvironmentDevelopment, types.StatusArchived)
	notRequested := createSelfBillingTestEnvironment(t, client, tenantB, types.EnvironmentProduction, types.StatusPublished)

	tests := []struct {
		name string
		ids  []string
		want map[string]types.EnvironmentType
	}{
		{
			name: "types_across_tenants_and_statuses",
			ids:  []string{prodA, sandboxA, archivedB, "env_missing"},
			want: map[string]types.EnvironmentType{
				prodA:     types.EnvironmentProduction,
				sandboxA:  types.EnvironmentDevelopment,
				archivedB: types.EnvironmentDevelopment,
			},
		},
		{
			name: "no_ids_reads_nothing",
			ids:  nil,
			want: map[string]types.EnvironmentType{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := repo.ListEnvironmentTypes(context.Background(), tt.ids)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, got, notRequested)
		})
	}
}

func TestSelfBillingRepository_ListBillingTenantIDs(t *testing.T) {
	client := newRealPostgresTestClient(t)
	repo := NewSelfBillingRepository(client, logger.NewNoopLogger())
	ctx := context.Background()
	scope := types.GenerateUUIDWithPrefix("scope")
	published := types.GenerateUUIDWithPrefix("tenant")
	archived := types.GenerateUUIDWithPrefix("tenant")
	billing := types.GenerateUUIDWithPrefix("tenant")
	foreign := types.GenerateUUIDWithPrefix("tenant")

	for _, row := range []struct {
		id     string
		scope  string
		status types.Status
	}{
		{published, scope, types.StatusPublished},
		{archived, scope, types.StatusArchived},
		{billing, scope, types.StatusPublished},
		{foreign, "", types.StatusPublished},
	} {
		_, err := client.Writer(ctx).Tenant.Create().
			SetID(row.id).
			SetName(row.id).
			SetBillingScope(row.scope).
			SetStatus(string(row.status)).
			Save(ctx)
		require.NoError(t, err)
	}

	for _, tt := range []struct {
		name   string
		status types.Status
		want   []string
	}{
		{"usage_includes_archived", "", []string{published, archived}},
		{"sync_only_published", types.StatusPublished, []string{published}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ids, err := repo.ListBillingTenantIDs(ctx, scope, billing, tt.status)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want, ids)
		})
	}
	ids, err := repo.ListBillingTenantIDs(ctx, "", billing, types.StatusPublished)
	require.NoError(t, err)
	assert.Contains(t, ids, foreign)
	assert.NotContains(t, ids, published)
}
