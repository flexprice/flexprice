package ent

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect/sql/schema"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/migrate"
	domaincd "github.com/flexprice/flexprice/internal/domain/customerdeletion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FLEXPRICE_TEST_POSTGRES_DSN must be a PostgreSQL URL; each run uses an isolated schema.
func newCustomerDeletionTestRepository(t *testing.T) (context.Context, *customerDeletionRepository) {
	t.Helper()
	dsn := os.Getenv("FLEXPRICE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLEXPRICE_TEST_POSTGRES_DSN to run PostgreSQL repository tests")
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Contains(t, []string{"postgres", "postgresql"}, u.Scheme)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	schemaName := strings.ToLower(types.GenerateUUIDWithPrefix("cdr_test"))
	_, err = db.Exec("CREATE SCHEMA " + pq.QuoteIdentifier(schemaName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec("DROP SCHEMA " + pq.QuoteIdentifier(schemaName) + " CASCADE")
		require.NoError(t, err)
	})
	query := u.Query()
	query.Set("search_path", schemaName)
	u.RawQuery = query.Encode()
	client, err := ent.Open("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "cdr_tenant"), "cdr_env")

	require.NoError(t, migrate.Create(ctx, client.Schema, []*schema.Table{
		tableWithoutForeignKeys(migrate.CustomerDeletionRequestsTable),
		tableWithoutForeignKeys(migrate.CustomerDeletionCategoriesTable),
	}, migrate.WithForeignKeys(false)))

	log := logger.NewNoopLogger()
	database := postgres.NewClient(&postgres.EntClients{Writer: client, Reader: client}, log, nil)
	return ctx, NewCustomerDeletionRepository(database, log).(*customerDeletionRepository)
}

// Copying the struct would copy its mutex
func tableWithoutForeignKeys(src *schema.Table) *schema.Table {
	return &schema.Table{
		Name:        src.Name,
		Columns:     src.Columns,
		PrimaryKey:  src.PrimaryKey,
		Indexes:     src.Indexes,
		Annotation:  src.Annotation,
		ForeignKeys: nil,
	}
}

func cdrFixture(ctx context.Context, id, customerID, externalID string) (*domaincd.CustomerDeletionRequest, []*domaincd.CustomerDeletionCategory) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	request := &domaincd.CustomerDeletionRequest{
		ID:              id,
		CustomerID:      customerID,
		ExternalID:      externalID,
		SubjectRef:      "ref_" + customerID,
		State:           types.CustomerDeletionStateSuppressed,
		RequestedAt:     now,
		RequestedVia:    types.CustomerDeletionRequestedViaAPI,
		RetentionPolicy: map[string]interface{}{},
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	categories := []*domaincd.CustomerDeletionCategory{
		{
			ID:          id + "_cat",
			Category:    types.CustomerDeletionCategoryCustomerPG,
			Disposition: types.CustomerDeletionDispositionPending,
			BaseModel:   types.GetDefaultBaseModel(ctx),
		},
	}
	return request, categories
}

func TestCustomerDeletionCreateAndRead(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	request, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, request, categories))

	got, err := repo.GetByCustomerID(ctx, "cust_1")
	require.NoError(t, err)
	assert.Equal(t, "cdr_1", got.ID)
	assert.Equal(t, types.CustomerDeletionStateSuppressed, got.State)

	byExternal, err := repo.GetByExternalID(ctx, "acme-1")
	require.NoError(t, err)
	assert.Equal(t, "cdr_1", byExternal.ID)

	stored, err := repo.ListCategories(ctx, "cdr_1")
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, types.CustomerDeletionCategoryCustomerPG, stored[0].Category)
}

func TestCustomerDeletionCreateRejectsZeroRequestedAt(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	request, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	request.RequestedAt = time.Time{}

	err := repo.Create(ctx, request, categories)
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err), "unexpected error: %v", err)
}

func TestCustomerDeletionCreateRejectsNilRequest(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	err := repo.Create(ctx, nil, nil)
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err), "unexpected error: %v", err)
}

func TestCustomerDeletionSecondOpenRequestRejected(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	first, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, first, categories))

	second, secondCategories := cdrFixture(ctx, "cdr_2", "cust_1", "acme-2")
	err := repo.Create(ctx, second, secondCategories)
	require.Error(t, err)
	assert.True(t, ierr.IsAlreadyExists(err), "unexpected error: %v", err)
}

func TestCustomerDeletionRepeatErasureAfterCompletion(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	first, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, first, categories))
	require.NoError(t, repo.UpdateState(ctx, "cdr_1",
		types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateCompleted))

	// Closed rows must not occupy the slot
	_, err := repo.GetByCustomerID(ctx, "cust_1")
	require.Error(t, err)
	assert.True(t, ierr.IsNotFound(err), "unexpected error: %v", err)

	repeat, repeatCategories := cdrFixture(ctx, "cdr_2", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, repeat, repeatCategories))

	got, err := repo.GetByCustomerID(ctx, "cust_1")
	require.NoError(t, err)
	assert.Equal(t, "cdr_2", got.ID)
}

func TestCustomerDeletionTerminalTransitionClearsExternalID(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	request, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, request, categories))
	require.NoError(t, repo.UpdateState(ctx, "cdr_1",
		types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateCompleted))

	_, err := repo.GetByExternalID(ctx, "acme-1")
	require.Error(t, err)
	assert.True(t, ierr.IsNotFound(err), "unexpected error: %v", err)
}

func TestCustomerDeletionUpdateStateRejectsIllegalTransition(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	request, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, request, categories))
	require.NoError(t, repo.UpdateState(ctx, "cdr_1",
		types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateCompleted))

	err := repo.UpdateState(ctx, "cdr_1",
		types.CustomerDeletionStateCompleted, types.CustomerDeletionStatePendingSuppression)
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err), "unexpected error: %v", err)
}

func TestCustomerDeletionUpdateStateRejectsWrongFromState(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	request, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, request, categories))

	err := repo.UpdateState(ctx, "cdr_1",
		types.CustomerDeletionStatePendingSuppression, types.CustomerDeletionStateSuppressed)
	require.Error(t, err)
	assert.True(t, ierr.IsNotFound(err), "unexpected error: %v", err)
}

func TestCustomerDeletionReadsAreTenantScoped(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	request, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, request, categories))

	otherCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "other_tenant"), "cdr_env")

	_, err := repo.GetByCustomerID(otherCtx, "cust_1")
	require.Error(t, err)
	assert.True(t, ierr.IsNotFound(err), "unexpected error: %v", err)

	_, err = repo.GetByExternalID(otherCtx, "acme-1")
	require.Error(t, err)
	assert.True(t, ierr.IsNotFound(err), "unexpected error: %v", err)

	stored, err := repo.ListCategories(otherCtx, "cdr_1")
	require.NoError(t, err)
	assert.Empty(t, stored)
}

func TestCustomerDeletionReusedExternalIDAccepted(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	first, categories := cdrFixture(ctx, "cdr_1", "cust_1", "acme-1")
	require.NoError(t, repo.Create(ctx, first, categories))
	require.NoError(t, repo.UpdateState(ctx, "cdr_1",
		types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateCompleted))

	reuse, reuseCategories := cdrFixture(ctx, "cdr_2", "cust_2", "acme-1")
	require.NoError(t, repo.Create(ctx, reuse, reuseCategories))

	got, err := repo.GetByExternalID(ctx, "acme-1")
	require.NoError(t, err)
	assert.Equal(t, "cdr_2", got.ID)
}

func TestCustomerDeletionListAndCount(t *testing.T) {
	ctx, repo := newCustomerDeletionTestRepository(t)

	for _, id := range []string{"1", "2", "3"} {
		request, categories := cdrFixture(ctx, "cdr_"+id, "cust_"+id, "acme-"+id)
		require.NoError(t, repo.Create(ctx, request, categories))
	}
	require.NoError(t, repo.UpdateState(ctx, "cdr_3", types.CustomerDeletionStateSuppressed, types.CustomerDeletionStateRedacting))

	all, err := repo.List(ctx, types.NewCustomerDeletionFilter())
	require.NoError(t, err)
	assert.Len(t, all, 3)

	filter := types.NewCustomerDeletionFilter()
	filter.States = []types.CustomerDeletionState{types.CustomerDeletionStateRedacting}
	redacting, err := repo.List(ctx, filter)
	require.NoError(t, err)
	require.Len(t, redacting, 1)
	assert.Equal(t, "cdr_3", redacting[0].ID)

	paged := types.NewCustomerDeletionFilter()
	paged.Limit = lo.ToPtr(2)
	page, err := repo.List(ctx, paged)
	require.NoError(t, err)
	assert.Len(t, page, 2)
	total, err := repo.Count(ctx, paged)
	require.NoError(t, err)
	assert.Equal(t, 3, total)

	grouped, err := repo.ListCategoriesByRequestIDs(ctx, []string{"cdr_1", "cdr_2"})
	require.NoError(t, err)
	assert.Len(t, grouped["cdr_1"], 1)
	assert.Len(t, grouped["cdr_2"], 1)

	otherCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "other_tenant"), "cdr_env")
	other, err := repo.List(otherCtx, types.NewCustomerDeletionFilter())
	require.NoError(t, err)
	assert.Empty(t, other)
}
