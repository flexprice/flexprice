package ent

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/banktransaction"
	domainBankTransaction "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type bankTransactionRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewBankTransactionRepository(client postgres.IClient, log *logger.Logger) domainBankTransaction.Repository {
	return &bankTransactionRepository{client: client, log: log}
}

func (r *bankTransactionRepository) CreateBulk(ctx context.Context, lines []*domainBankTransaction.BankTransaction) error {
	if len(lines) == 0 {
		return nil
	}
	client := r.client.Writer(ctx)
	builders := make([]*ent.BankTransactionCreate, 0, len(lines))
	for _, b := range lines {
		builders = append(builders, client.BankTransaction.Create().
			SetID(b.ID).
			SetTenantID(b.TenantID).
			SetEnvironmentID(b.EnvironmentID).
			SetStatus(string(b.Status)).
			SetCreatedAt(b.CreatedAt).
			SetUpdatedAt(b.UpdatedAt).
			SetCreatedBy(b.CreatedBy).
			SetUpdatedBy(b.UpdatedBy).
			SetFingerprint(b.Fingerprint).
			SetNillableTransactionKey(b.TransactionKey).
			SetNillableFileSha256(b.FileSHA256).
			SetNillableFileName(b.FileName).
			SetAmount(b.Amount).
			SetCurrency(b.Currency).
			SetValueDate(b.ValueDate).
			SetNillableNarration(b.Narration).
			SetNillablePayerName(b.PayerName).
			SetNillablePayerAccount(b.PayerAccount).
			SetSource(b.Source).
			SetReconciliationStatus(b.ReconciliationStatus).
			SetNillableIgnoreReason(b.IgnoreReason).
			SetMatchEvidence(b.Evidence()))
	}
	if _, err := client.BankTransaction.CreateBulk(builders...).Save(ctx); err != nil {
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).WithHint("A line of this statement is already imported").Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).WithHint("Failed to save the bank transactions").Mark(ierr.ErrDatabase)
	}
	return nil
}

func (r *bankTransactionRepository) Get(ctx context.Context, id string) (*domainBankTransaction.BankTransaction, error) {
	row, err := r.client.Reader(ctx).BankTransaction.Query().
		Where(
			banktransaction.ID(id),
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
			banktransaction.Status(string(types.StatusPublished)),
		).
		Only(ctx)
	if err != nil {
		return nil, r.notFoundOr(err, id)
	}
	return domainBankTransaction.FromEnt(row), nil
}

func (r *bankTransactionRepository) GetForUpdate(ctx context.Context, id string) (*domainBankTransaction.BankTransaction, error) {
	client := r.client.Writer(ctx)
	rows, err := client.QueryContext(ctx, `SELECT id FROM bank_transactions WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' FOR UPDATE`,
		id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to lock the bank transaction").Mark(ierr.ErrDatabase)
	}
	// Close the rows before the next query on the same connection.
	found := rows.Next()
	rowErr := rows.Err()
	rows.Close() // #nosec G104 -- best-effort close, error non-fatal
	if rowErr != nil {
		return nil, ierr.WithError(rowErr).WithHint("Failed to lock the bank transaction").Mark(ierr.ErrDatabase)
	}
	if !found {
		return nil, r.notFoundOr(&ent.NotFoundError{}, id)
	}
	row, err := client.BankTransaction.Query().Where(banktransaction.ID(id)).Only(ctx)
	if err != nil {
		return nil, r.notFoundOr(err, id)
	}
	return domainBankTransaction.FromEnt(row), nil
}

func (r *bankTransactionRepository) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*domainBankTransaction.BankTransaction, error) {
	query := r.client.Reader(ctx).BankTransaction.Query().
		Where(
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
			banktransaction.Status(string(types.StatusPublished)),
		)
	if filter == nil {
		filter = types.NewNoLimitBankTransactionFilter()
	}
	if len(filter.IDs) > 0 {
		query = query.Where(banktransaction.IDIn(filter.IDs...))
	}
	if len(filter.ReconciliationStatuses) > 0 {
		query = query.Where(banktransaction.ReconciliationStatusIn(filter.ReconciliationStatuses...))
	}
	if filter.FileSHA256 != nil {
		query = query.Where(banktransaction.FileSha256(*filter.FileSHA256))
	}
	if len(filter.Fingerprints) > 0 {
		query = query.Where(banktransaction.FingerprintIn(filter.Fingerprints...))
	}
	if len(filter.TransactionKeys) > 0 {
		query = query.Where(banktransaction.TransactionKeyIn(filter.TransactionKeys...))
	}
	if filter.Currency != "" {
		query = query.Where(banktransaction.CurrencyEqualFold(filter.Currency))
	}
	query = query.Order(ent.Asc(banktransaction.FieldValueDate), ent.Asc(banktransaction.FieldID))
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		query = query.Limit(filter.GetLimit()).Offset(filter.GetOffset())
	}
	rows, err := query.All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list bank transactions").Mark(ierr.ErrDatabase)
	}
	return lo.Map(rows, func(row *ent.BankTransaction, _ int) *domainBankTransaction.BankTransaction {
		return domainBankTransaction.FromEnt(row)
	}), nil
}

func (r *bankTransactionRepository) Update(ctx context.Context, b *domainBankTransaction.BankTransaction) error {
	update := r.updateOne(ctx, b).
		SetReconciliationStatus(b.ReconciliationStatus).
		SetSplit(b.Split)
	setOrClear(b.IgnoreReason, func(v string) { update.SetIgnoreReason(v) }, func() { update.ClearIgnoreReason() })
	setOrClear(b.DuplicateOfID, func(v string) { update.SetDuplicateOfID(v) }, func() { update.ClearDuplicateOfID() })
	setOrClear(b.CustomerID, func(v string) { update.SetCustomerID(v) }, func() { update.ClearCustomerID() })
	setOrClear(b.ConfirmedBy, func(v string) { update.SetConfirmedBy(v) }, func() { update.ClearConfirmedBy() })
	setOrClear(b.ConfirmedAt, func(v time.Time) { update.SetConfirmedAt(v) }, func() { update.ClearConfirmedAt() })
	if b.Split == nil {
		update.ClearSplit()
	}
	return r.save(ctx, update, b.ID)
}

func (r *bankTransactionRepository) SaveSuggestion(ctx context.Context, b *domainBankTransaction.BankTransaction) error {
	update := r.updateOne(ctx, b).
		Where(banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending))
	setOrClear(b.Classification, func(v types.MatchClassification) { update.SetClassification(v) }, func() { update.ClearClassification() })
	setOrClear(b.ClassificationVersion, func(v string) { update.SetClassificationVersion(v) }, func() { update.ClearClassificationVersion() })
	setOrClear(b.ClassifiedAt, func(v time.Time) { update.SetClassifiedAt(v) }, func() { update.ClearClassifiedAt() })
	setOrClear(b.SuggestedCustomerID, func(v string) { update.SetSuggestedCustomerID(v) }, func() { update.ClearSuggestedCustomerID() })
	if b.SuggestedSplit != nil {
		update.SetSuggestedSplit(b.SuggestedSplit)
	} else {
		update.ClearSuggestedSplit()
	}
	if b.MatchEvidence != nil {
		update.SetMatchEvidence(b.MatchEvidence)
	} else {
		update.ClearMatchEvidence()
	}
	_, err := update.Save(ctx)
	if ent.IsNotFound(err) {
		// The line was decided meanwhile; its suggestion no longer matters.
		return nil
	}
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to save the bank transaction's suggestion").Mark(ierr.ErrDatabase)
	}
	return nil
}

func (r *bankTransactionRepository) ResetSuggestion(ctx context.Context, b *domainBankTransaction.BankTransaction, version string) (bool, error) {
	_, err := r.updateOne(ctx, b).
		Where(
			banktransaction.ReconciliationStatusEQ(types.BankTransactionStatusPending),
			banktransaction.ClassificationVersion(version),
			banktransaction.CustomerIDIsNil(),
			banktransaction.SplitIsNil(),
		).
		ClearClassification().ClearClassificationVersion().ClearClassifiedAt().
		ClearSuggestedCustomerID().ClearSuggestedSplit().
		SetMatchEvidence(b.MatchEvidence).
		Save(ctx)
	if ent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, ierr.WithError(err).WithHint("Failed to reset the bank transaction's suggestion").Mark(ierr.ErrDatabase)
	}
	return true, nil
}

func (r *bankTransactionRepository) updateOne(ctx context.Context, b *domainBankTransaction.BankTransaction) *ent.BankTransactionUpdateOne {
	return r.client.Writer(ctx).BankTransaction.UpdateOneID(b.ID).
		Where(
			banktransaction.TenantID(types.GetTenantID(ctx)),
			banktransaction.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		SetUpdatedAt(b.UpdatedAt).
		SetUpdatedBy(types.GetUserID(ctx))
}

func (r *bankTransactionRepository) save(ctx context.Context, update *ent.BankTransactionUpdateOne, id string) error {
	if _, err := update.Save(ctx); err != nil {
		return r.notFoundOr(err, id)
	}
	return nil
}

func (r *bankTransactionRepository) notFoundOr(err error, id string) error {
	if ent.IsNotFound(err) {
		return ierr.WithError(err).
			WithHintf("Bank transaction %s was not found", id).
			WithReportableDetails(map[string]any{"bank_transaction_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return ierr.WithError(err).WithHint("Failed to read the bank transaction").Mark(ierr.ErrDatabase)
}
