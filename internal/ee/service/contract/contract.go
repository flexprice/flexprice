package contract

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	contractagent "github.com/flexprice/flexprice/internal/ee/agents/services/extraction/contract"
	ierr "github.com/flexprice/flexprice/internal/errors"
	contractRepo "github.com/flexprice/flexprice/internal/repository/contract"
	"github.com/flexprice/flexprice/internal/types"
)

// ContractService keeps each subscription's contract in step with the subscription.
type ContractService interface {
	SyncForSubscription(ctx context.Context, sub *subscription.Subscription) (*domainContract.Contract, error)
	ArchiveForSubscription(ctx context.Context, subscriptionID string) error
	GetContract(ctx context.Context, id string) (*dto.ContractResponse, error)
	GetContracts(ctx context.Context, filter *contractRepo.Filter) (*dto.ListContractsResponse, error)
}

type contractService struct {
	contractRepo contractRepo.Repository
}

func NewContractService(contractRepo contractRepo.Repository) ContractService {
	return &contractService{contractRepo: contractRepo}
}

// SyncForSubscription creates the subscription's contract if missing and derives its status; it is idempotent.
func (s *contractService) SyncForSubscription(ctx context.Context, sub *subscription.Subscription) (*domainContract.Contract, error) {
	existing, err := s.contractRepo.GetBySubscriptionID(ctx, sub.ID)
	if ierr.IsNotFound(err) {
		existing, err = s.createForSubscription(ctx, sub)
	}
	if err != nil {
		return nil, err
	}

	next := deriveContractStatus(sub, existing, clock.Now())
	if err := s.contractRepo.Update(ctx, next); err != nil {
		return nil, err
	}
	return next, nil
}

// ArchiveForSubscription archives the draft contract of an abandoned draft subscription.
func (s *contractService) ArchiveForSubscription(ctx context.Context, subscriptionID string) error {
	existing, err := s.contractRepo.GetBySubscriptionID(ctx, subscriptionID)
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	if existing.ContractStatus() != types.ContractStatusDraft {
		return nil
	}

	return s.contractRepo.Update(ctx, domainContract.NewBuilder(existing).WithStatus(types.StatusArchived).Build())
}

// GetContract returns the contract with its associations.
func (s *contractService) GetContract(ctx context.Context, id string) (*dto.ContractResponse, error) {
	c, err := s.contractRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	associations, err := s.contractRepo.ListAssociations(ctx, id)
	if err != nil {
		return nil, err
	}
	resp := dto.NewContractResponse(c).WithAssociations(associations)
	resp.Name = s.contractName(c)
	resp.DocumentTitle = s.documentTitle(c)
	resp.Extraction = s.withContractName(resp.Extraction, resp.Name)
	return resp, nil
}

func (s *contractService) GetContracts(ctx context.Context, filter *contractRepo.Filter) (*dto.ListContractsResponse, error) {
	if filter == nil {
		filter = contractRepo.NewFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	contracts, err := s.contractRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count := len(contracts)
	if !filter.IsUnlimited() {
		count, err = s.contractRepo.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
	}

	return &dto.ListContractsResponse{
		Items: lo.Map(contracts, func(c *domainContract.Contract, _ int) *dto.ContractResponse {
			resp := dto.NewContractResponse(c).WithoutExtraction()
			resp.Name = s.contractName(c)
			resp.DocumentTitle = s.documentTitle(c)
			return resp
		}),
		Pagination: types.NewPaginationResponse(count, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *contractService) createForSubscription(ctx context.Context, sub *subscription.Subscription) (*domainContract.Contract, error) {
	now := clock.Now()
	c := domainContract.NewBuilder(nil).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT)).
		WithCustomerID(sub.CustomerID).
		WithCurrency(sub.Currency).
		WithTermEnd(sub.EndDate).
		WithContractStatus(types.ContractStatusDraft).
		WithStatus(types.StatusPublished).
		WithCreatedAt(now).
		WithUpdatedAt(now).
		Build()

	a := domainContract.NewAssociationBuilder(nil).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CONTRACT_ASSOCIATION)).
		WithContractID(c.ID()).
		WithEntityType(types.RevRecEntityTypeSubscription).
		WithEntityID(sub.ID).
		WithStatus(types.StatusPublished).
		WithCreatedAt(now).
		Build()

	err := s.contractRepo.CreateWithAssociation(ctx, c, a)
	if ierr.IsAlreadyExists(err) {
		return s.contractRepo.GetBySubscriptionID(ctx, sub.ID)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// contractName is the name the reviewer gave the contract, else "Customer · Contract type · Start month"; empty for none read.
func (s *contractService) contractName(c *domainContract.Contract) string {
	var doc reviewDoc
	if raw := c.Review(); len(raw) > 0 && json.Unmarshal(raw, &doc) == nil {
		if name := strings.TrimSpace(doc.Values[contractNamePath]); name != "" {
			return name
		}
	}
	var out extraction.Extraction
	if raw := c.Extraction(); len(raw) > 0 && json.Unmarshal(raw, &out) == nil && out.Result != nil {
		r := *out.Result
		// The reviewer's corrections to what the name is built from.
		for path, term := range map[string]*extraction.Term{
			"customer.legal_name": &r.Customer.LegalName,
			"term.effective_date": &r.Term.EffectiveDate,
			"contract_type":       &r.ContractType,
		} {
			if v, ok := doc.Values[path]; ok {
				term.Value = v
			}
		}
		return suggestedContractName(&r)
	}
	return ""
}

const contractNamePath = "contract_name"

// withContractName gives an extraction read before contracts were named the name they now carry, so the
// review shows it; one that already has a name, or anything that is not an extraction, is returned as is.
func (s *contractService) withContractName(raw json.RawMessage, name string) json.RawMessage {
	var out map[string]json.RawMessage
	if name == "" || len(raw) == 0 || json.Unmarshal(raw, &out) != nil || out["result"] == nil {
		return raw
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(out["result"], &result) != nil {
		return raw
	}
	var current extraction.Term
	if t, ok := result[contractNamePath]; ok && json.Unmarshal(t, &current) == nil && strings.TrimSpace(current.Value) != "" {
		return raw
	}
	term, err := json.Marshal(extraction.Term{Value: name, Confidence: 100})
	if err != nil {
		return raw
	}
	result[contractNamePath] = term
	if out["result"], err = json.Marshal(result); err != nil {
		return raw
	}
	patched, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return patched
}

// documentTitle is the title printed on the order form, else on the first document read; empty for none.
func (s *contractService) documentTitle(c *domainContract.Contract) string {
	var out extraction.Extraction
	if raw := c.Extraction(); len(raw) == 0 || json.Unmarshal(raw, &out) != nil || out.Result == nil {
		return ""
	}
	docs := out.Result.Documents
	if doc, ok := lo.Find(docs, func(d extraction.Document) bool { return d.Type == contractagent.DocumentTypeOrderForm }); ok {
		return strings.TrimSpace(doc.Title)
	}
	if len(docs) > 0 {
		return strings.TrimSpace(docs[0].Title)
	}
	return ""
}

// deriveContractStatus returns the contract after applying the subscription's current state.
// ended and cancelled are terminal; an active contract stays active through incomplete and pause.
func deriveContractStatus(sub *subscription.Subscription, existing *domainContract.Contract, now time.Time) *domainContract.Contract {
	b := domainContract.NewBuilder(existing)

	switch existing.ContractStatus() {
	case types.ContractStatusDraft:
		b.WithTermEnd(sub.EndDate)
		switch sub.SubscriptionStatus {
		case types.SubscriptionStatusActive, types.SubscriptionStatusPaused:
			b.WithContractStatus(types.ContractStatusActive).WithTermStart(lo.ToPtr(sub.StartDate))
		case types.SubscriptionStatusCancelled:
			// Cancelled after its start, it delivered service and ended, e.g. first synced after reaching its end date.
			if sub.CancelledAt != nil && sub.CancelledAt.After(sub.StartDate) {
				b.WithContractStatus(types.ContractStatusEnded).WithTermStart(lo.ToPtr(sub.StartDate)).WithEndedAt(sub.CancelledAt)
			} else {
				b.WithContractStatus(types.ContractStatusCancelled)
			}
		}

	case types.ContractStatusActive:
		b.WithTermEnd(sub.EndDate)
		if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
			b.WithContractStatus(types.ContractStatusEnded).WithEndedAt(lo.Ternary(sub.CancelledAt != nil, sub.CancelledAt, &now))
		}
	}

	return b.Build()
}
