package contract

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	unverifiedSignalPenalty = 15
	runnerUpMargin          = 10
)

var identitySignals = []string{customersuggestion.SignalAlias, customersuggestion.SignalExactName, customersuggestion.SignalEmailExact, customersuggestion.SignalEmailDomain}

// MatchCustomer runs the matching agent for a completed extraction and stores its verified answer.
// It does nothing once the match has left the pending state, so retries are safe.
func (c *contractIngestService) MatchCustomer(ctx context.Context, contractID string) error {
	contract, out, err := c.loadExtraction(ctx, contractID)
	if err != nil || out == nil {
		return err
	}
	if out.Result.CustomerMatch != nil && out.Result.CustomerMatch.Status != types.ContractCustomerMatchPending {
		return nil
	}

	match, err := c.findCustomer(ctx, out.Result.Customer)
	if err != nil {
		return err
	}
	if err := c.saveMatch(ctx, contract, out, match); err != nil {
		return err
	}

	c.logger.Info(ctx, "contract customer matched",
		"contract_id", contractID,
		"status", match.Status,
		"customer_id", match.CustomerID,
		"candidates", len(match.Candidates),
		"steps", match.Steps)
	return nil
}

// MarkCustomerMatchUnavailable records that matching could not run, so the reviewer picks the customer by hand.
func (c *contractIngestService) MarkCustomerMatchUnavailable(ctx context.Context, contractID, reason string) error {
	contract, out, err := c.loadExtraction(ctx, contractID)
	if err != nil || out == nil {
		return err
	}
	if out.Result.CustomerMatch != nil && out.Result.CustomerMatch.Status != types.ContractCustomerMatchPending {
		return nil
	}
	return c.saveMatch(ctx, contract, out, &extraction.CustomerMatch{
		Status: types.ContractCustomerMatchUnavailable,
		Reason: c.truncate(reason, maxErrorLength),
	})
}

func (c *contractIngestService) initialMatch() *extraction.CustomerMatch {
	if c.config != nil && !c.config.CustomerMatch.Enabled {
		return &extraction.CustomerMatch{Status: types.ContractCustomerMatchUnavailable, Reason: "Customer matching is turned off"}
	}
	if !c.matchingEnabled() {
		return &extraction.CustomerMatch{Status: types.ContractCustomerMatchUnavailable, Reason: "Customer matching is unavailable"}
	}

	return &extraction.CustomerMatch{Status: types.ContractCustomerMatchPending}
}

func (c *contractIngestService) findCustomer(ctx context.Context, cust extraction.Customer) (*extraction.CustomerMatch, error) {
	address := []string{}
	for _, part := range []extraction.Term{cust.Line1, cust.Line2, cust.City, cust.State, cust.PostalCode, cust.Country} {
		if part.IsSet() {
			address = append(address, part.Value)
		}
	}
	query := &customersuggestion.CustomerQuery{
		Name:    strings.TrimSpace(cust.LegalName.Value),
		Email:   strings.TrimSpace(cust.BillingEmail.Value),
		Address: strings.Join(address, ", "),
		Contact: strings.TrimSpace(cust.PrimaryContact.Value),
	}
	if query.Name == "" && query.Email == "" {
		return &extraction.CustomerMatch{Status: types.ContractCustomerMatchNew, Reason: "No customer name or email in the contract"}, nil
	}

	suggested, err := c.matcher.Suggest(ctx, &customersuggestion.CustomerRequest{
		Subject: types.SuggestionSubjectContract,
		Items:   []*customersuggestion.CustomerQuery{query},
	})
	if err != nil {
		return nil, err
	}
	if len(suggested) == 0 {
		return nil, ierr.NewError("customer suggestion returned no answer").Mark(ierr.ErrInternal)
	}

	match, err := c.verify(ctx, query, suggested[0].GetCustomer())
	if err != nil {
		return nil, err
	}
	// Without the AI only an alias can match; finding none says nothing about the other customers.
	if match.Status == types.ContractCustomerMatchNew && !c.matcher.IsConfigured() {
		return &extraction.CustomerMatch{Status: types.ContractCustomerMatchUnavailable, Reason: "Customer matching is unavailable"}, nil
	}
	return match, nil
}

// verify re-reads every candidate and re-checks the signals that can be checked, lowering the score
// of claims that do not hold, then decides the status from the thresholds. A candidate is linked
// automatically only when every claim it makes holds.
func (c *contractIngestService) verify(ctx context.Context, query *customersuggestion.CustomerQuery, suggested *suggestion.CustomerSuggestion) (*extraction.CustomerMatch, error) {
	if suggested == nil {
		suggested = &suggestion.CustomerSuggestion{}
	}
	candidates := []extraction.MatchCandidate{}
	unsupported := map[string]bool{}
	for _, cand := range suggested.Candidates {
		customer, err := c.publishedCustomer(ctx, cand.CustomerID)
		if ierr.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		record := customersuggestion.NewCustomerRecord(customer.Customer)
		signals, dropped := c.checkSignals(query, record, cand.Evidence.Signals)
		unsupported[record.ID] = dropped > 0 || !lo.Some(signals, identitySignals)
		confidence := max(0, cand.Evidence.Confidence-dropped*unverifiedSignalPenalty)
		if confidence < c.possibleThreshold() {
			continue
		}
		candidates = append(candidates, extraction.MatchCandidate{
			CustomerID: record.ID,
			Name:       record.Name,
			Email:      record.Email,
			Confidence: confidence,
			MatchedOn:  signals,
			Reason:     cand.Evidence.Reason,
		})
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Confidence > candidates[j].Confidence })

	// Every candidate of one run carries the same model and steps; the top one is read.
	match := &extraction.CustomerMatch{Status: types.ContractCustomerMatchNew, Candidates: candidates}
	if len(suggested.Candidates) > 0 && suggested.Candidates[0].Evidence != nil {
		match.Model, match.Steps = suggested.Candidates[0].Evidence.Model, suggested.Candidates[0].Evidence.Steps
	}
	if len(candidates) == 0 {
		match.Reason = "No existing customer matched"
		return match, nil
	}

	top := candidates[0]
	clearWinner := len(candidates) == 1 || candidates[1].Confidence < top.Confidence-runnerUpMargin
	if top.CustomerID == suggested.GetBestCustomerID() && top.Confidence >= c.existingThreshold() && clearWinner && !unsupported[top.CustomerID] {
		match.Status = types.ContractCustomerMatchExisting
		match.CustomerID = top.CustomerID
		match.Name = top.Name
		match.Confidence = top.Confidence
		match.MatchedOn = top.MatchedOn
		match.Reason = top.Reason
		return match, nil
	}
	match.Status = types.ContractCustomerMatchPossible
	match.Confidence = top.Confidence
	match.Reason = "More than one customer could match, or the best match is not certain"
	return match, nil
}

// checkSignals keeps the signals that hold against the stored customer and counts the claims that do not.
func (c *contractIngestService) checkSignals(query *customersuggestion.CustomerQuery, record *customersuggestion.CustomerRecord, claimed []string) ([]string, int) {
	kept := []string{}
	dropped := 0
	for _, e := range lo.Uniq(claimed) {
		if c.signalHolds(query, record, e) {
			kept = append(kept, e)
		} else {
			dropped++
		}
	}
	return kept, dropped
}

func (c *contractIngestService) signalHolds(query *customersuggestion.CustomerQuery, record *customersuggestion.CustomerRecord, signal string) bool {
	switch signal {
	case customersuggestion.SignalExactName:
		name := customersuggestion.NormalizeName(query.Name)
		return name != "" && name == customersuggestion.NormalizeName(record.Name)
	case customersuggestion.SignalEmailExact:
		return query.Email != "" && strings.EqualFold(query.Email, record.Email)
	case customersuggestion.SignalEmailDomain:
		domain := customersuggestion.CompanyDomain(query.Email)
		return domain != "" && domain == customersuggestion.CompanyDomain(record.Email)
	case customersuggestion.SignalAddress, customersuggestion.SignalContactPerson:
		text, stored := query.Address, record.City
		if signal == customersuggestion.SignalContactPerson {
			text, stored = query.Contact, record.Contact
		}
		want := customersuggestion.NormalizeName(stored)
		return want != "" && strings.Contains(" "+customersuggestion.NormalizeName(text)+" ", " "+want+" ")
	case customersuggestion.SignalNameVariant:
		return true
	case customersuggestion.SignalAlias:
		// Only the rules set it, from an alias a person confirmed for this customer.
		return true
	default:
		return false
	}
}

// publishedCustomer reads a published customer; any other status is not found.
func (c *contractIngestService) publishedCustomer(ctx context.Context, id string) (*dto.CustomerResponse, error) {
	resp, err := c.customers.GetCustomer(ctx, id)
	if err != nil {
		return nil, err
	}
	if resp.Customer == nil || (resp.Customer.Status != "" && resp.Customer.Status != types.StatusPublished) {
		return nil, ierr.NewError("customer not found").Mark(ierr.ErrNotFound)
	}
	return resp, nil
}

func (c *contractIngestService) loadExtraction(ctx context.Context, contractID string) (*domainContract.Contract, *extraction.Extraction, error) {
	contract, err := c.contracts.GetByID(ctx, contractID)
	if err != nil {
		return nil, nil, err
	}
	if contract.ExtractionStatus() != types.ContractExtractionStatusCompleted || len(contract.Extraction()) == 0 {
		return contract, nil, nil
	}
	var out extraction.Extraction
	if err := json.Unmarshal(contract.Extraction(), &out); err != nil {
		return nil, nil, ierr.WithError(err).
			WithHint("The stored extraction could not be read").
			Mark(ierr.ErrInternal)
	}
	if out.Result == nil {
		return contract, nil, nil
	}
	return contract, &out, nil
}

func (c *contractIngestService) saveMatch(ctx context.Context, contract *domainContract.Contract, out *extraction.Extraction, match *extraction.CustomerMatch) error {
	out.Result.CustomerMatch = match
	raw, err := json.Marshal(out)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to save the customer match").
			Mark(ierr.ErrInternal)
	}
	return c.contracts.Update(ctx, domainContract.NewBuilder(contract).WithExtraction(raw).Build())
}

// matchingEnabled reports whether matching runs. It runs without the AI too: a confirmed alias still resolves.
func (c *contractIngestService) matchingEnabled() bool {
	return c.config != nil && c.config.CustomerMatch.Enabled && c.matcher != nil
}

func (c *contractIngestService) existingThreshold() int {
	if c.config != nil && c.config.CustomerMatch.ExistingThreshold > 0 {
		return c.config.CustomerMatch.ExistingThreshold
	}
	return DefaultExistingThreshold
}

func (c *contractIngestService) possibleThreshold() int {
	if c.config != nil && c.config.CustomerMatch.PossibleThreshold > 0 {
		return c.config.CustomerMatch.PossibleThreshold
	}
	return DefaultPossibleThreshold
}
