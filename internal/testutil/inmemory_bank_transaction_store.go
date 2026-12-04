package testutil

import (
	"context"
	"sort"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryBankTransactionStore implements banktransaction.Repository, scoped by tenant and environment like the SQL.
type InMemoryBankTransactionStore struct {
	mu   sync.Mutex
	rows map[string]*banktransaction.BankTransaction
}

func NewInMemoryBankTransactionStore() *InMemoryBankTransactionStore {
	return &InMemoryBankTransactionStore{rows: map[string]*banktransaction.BankTransaction{}}
}

func (s *InMemoryBankTransactionStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = map[string]*banktransaction.BankTransaction{}
}

func (s *InMemoryBankTransactionStore) visible(ctx context.Context, b *banktransaction.BankTransaction) bool {
	return b.TenantID == types.GetTenantID(ctx) && b.EnvironmentID == types.GetEnvironmentID(ctx) && b.Status == types.StatusPublished
}

// copyOf returns a detached copy, as reading a row from the database would.
func copyOf(b *banktransaction.BankTransaction) *banktransaction.BankTransaction {
	c := *b
	return &c
}

func (s *InMemoryBankTransactionStore) CreateBulk(ctx context.Context, lines []*banktransaction.BankTransaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range lines {
		for _, existing := range s.rows {
			if s.visible(ctx, existing) && existing.Fingerprint == line.Fingerprint {
				return ierr.NewError("bank transaction already exists").WithHint("This statement line was imported before").Mark(ierr.ErrAlreadyExists)
			}
		}
	}
	for _, line := range lines {
		s.rows[line.ID] = copyOf(line)
	}
	return nil
}

func (s *InMemoryBankTransactionStore) Get(ctx context.Context, id string) (*banktransaction.BankTransaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.rows[id]
	if !ok || !s.visible(ctx, b) {
		return nil, ierr.NewError("bank transaction not found").WithHint("Bank transaction not found").Mark(ierr.ErrNotFound)
	}
	return copyOf(b), nil
}

func (s *InMemoryBankTransactionStore) GetForUpdate(ctx context.Context, id string) (*banktransaction.BankTransaction, error) {
	return s.Get(ctx, id)
}

func (s *InMemoryBankTransactionStore) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*banktransaction.BankTransaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*banktransaction.BankTransaction
	for _, b := range s.rows {
		switch {
		case !s.visible(ctx, b),
			len(filter.IDs) > 0 && !lo.Contains(filter.IDs, b.ID),
			len(filter.ReconciliationStatuses) > 0 && !lo.Contains(filter.ReconciliationStatuses, b.ReconciliationStatus),
			filter.FileSHA256 != nil && lo.FromPtr(b.FileSHA256) != *filter.FileSHA256,
			len(filter.Fingerprints) > 0 && !lo.Contains(filter.Fingerprints, b.Fingerprint),
			len(filter.TransactionKeys) > 0 && !lo.Contains(filter.TransactionKeys, lo.FromPtr(b.TransactionKey)):
			continue
		}
		result = append(result, copyOf(b))
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].ValueDate.Equal(result[j].ValueDate) {
			return result[i].ValueDate.Before(result[j].ValueDate)
		}
		return result[i].ID < result[j].ID
	})
	if filter.QueryFilter != nil && !filter.IsUnlimited() {
		start := min(filter.GetOffset(), len(result))
		result = result[start:min(start+filter.GetLimit(), len(result))]
	}
	return result, nil
}

func (s *InMemoryBankTransactionStore) Update(ctx context.Context, line *banktransaction.BankTransaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.rows[line.ID]
	if !ok || !s.visible(ctx, b) {
		return ierr.NewError("bank transaction not found").WithHint("Bank transaction not found").Mark(ierr.ErrNotFound)
	}
	b.ReconciliationStatus = line.ReconciliationStatus
	b.IgnoreReason = line.IgnoreReason
	b.DuplicateOfID = line.DuplicateOfID
	b.CustomerID, b.Split = line.CustomerID, line.Split
	b.ConfirmedBy, b.ConfirmedAt = line.ConfirmedBy, line.ConfirmedAt
	b.UpdatedAt, b.UpdatedBy = line.UpdatedAt, types.GetUserID(ctx)
	return nil
}

func (s *InMemoryBankTransactionStore) SaveSuggestion(ctx context.Context, line *banktransaction.BankTransaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.rows[line.ID]
	if !ok || !s.visible(ctx, b) || !b.IsPending() {
		return nil
	}
	b.Classification, b.ClassificationVersion, b.ClassifiedAt = line.Classification, line.ClassificationVersion, line.ClassifiedAt
	b.SuggestedCustomerID, b.SuggestedSplit = line.SuggestedCustomerID, line.SuggestedSplit
	b.MatchEvidence = line.MatchEvidence
	b.UpdatedAt = line.UpdatedAt
	return nil
}
