package pob

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// PerformanceObligation is a promise inside a contract: one per Product and recognition method.
type PerformanceObligation struct {
	id                 string
	contractID         string
	productID          string
	allocatedAmount    decimal.Decimal
	name               string
	recognitionMethod  types.RecognitionMethod
	amortizationMethod types.AmortizationMethod
	serviceStart       time.Time
	serviceEnd         *time.Time
	pobStatus          types.PerformanceObligationStatus
	status             types.Status
	createdAt          time.Time
	updatedAt          time.Time
}

func (p *PerformanceObligation) ID() string {
	if p == nil {
		return ""
	}
	return p.id
}

func (p *PerformanceObligation) ContractID() string {
	if p == nil {
		return ""
	}
	return p.contractID
}

func (p *PerformanceObligation) ProductID() string {
	if p == nil {
		return ""
	}
	return p.productID
}

// AllocatedAmount is the fixed consideration allocated to the POB; 0 for a variable-only POB.
func (p *PerformanceObligation) AllocatedAmount() decimal.Decimal {
	if p == nil {
		return decimal.Zero
	}
	return p.allocatedAmount
}

func (p *PerformanceObligation) Name() string {
	if p == nil {
		return ""
	}
	return p.name
}

func (p *PerformanceObligation) RecognitionMethod() types.RecognitionMethod {
	if p == nil {
		return ""
	}
	return p.recognitionMethod
}

func (p *PerformanceObligation) AmortizationMethod() types.AmortizationMethod {
	if p == nil {
		return ""
	}
	return p.amortizationMethod
}

func (p *PerformanceObligation) ServiceStart() time.Time {
	if p == nil {
		return time.Time{}
	}
	return p.serviceStart
}

func (p *PerformanceObligation) ServiceEnd() *time.Time {
	if p == nil {
		return nil
	}
	return p.serviceEnd
}

func (p *PerformanceObligation) POBStatus() types.PerformanceObligationStatus {
	if p == nil {
		return ""
	}
	return p.pobStatus
}

func (p *PerformanceObligation) Status() types.Status {
	if p == nil {
		return ""
	}
	return p.status
}

func (p *PerformanceObligation) CreatedAt() time.Time {
	if p == nil {
		return time.Time{}
	}
	return p.createdAt
}

func (p *PerformanceObligation) UpdatedAt() time.Time {
	if p == nil {
		return time.Time{}
	}
	return p.updatedAt
}

// Earned posts what the journal is missing for the POB on day. earned is its earned-to-date rounded to the currency,
// billed what billing has put in deferred, recognized the revenue already posted, offset the deferred already moved out.
// e.g. a $1,200 annual prepaid from Jan 1, on Jan 31: earned 100, billed 1,200 → Dr deferred 100 / Cr revenue 100.
func (p *PerformanceObligation) Earned(c *contract.Contract, day time.Time, status types.JournalEntryStatus, earned, billed, recognized, offset decimal.Decimal) []*journal.Entry {
	// Recognition posts only what the journal is missing.
	toRecognize := earned.Sub(recognized)
	// What is both billed and earned sits in deferred and unbilled at once; earlier offsets removed part of it.
	toOffset := decimal.Min(billed, earned).Sub(offset)

	entry := func(eventType types.JournalEventType, from, to types.LedgerAccountKey, amount decimal.Decimal) *journal.Entry {
		return journal.NewBuilder(nil).
			WithEventType(eventType).
			WithSource(types.RevRecEntityTypePOB, p.id).
			WithBusinessDate(day).
			WithCustomerID(c.CustomerID()).
			WithContractID(p.contractID).
			WithCurrency(c.Currency()).
			WithEntryStatus(status).
			WithLines(journal.LinesFrom([]journal.Posting{
				{Account: from, Amount: amount.Neg(), POBID: p.id, ProductID: p.productID},
				{Account: to, Amount: amount, POBID: p.id, ProductID: p.productID},
			})).
			Build()
	}

	// e.g. arrears Feb 28: [revenue_earned Dr unbilled 250 / Cr revenue 250, revenue_offset Dr deferred 300 / Cr unbilled 300]
	entries := []*journal.Entry{
		entry(types.JournalEventRevenueEarned, types.LedgerAccountUnbilledReceivable, types.LedgerAccountRevenue, toRecognize),
		entry(types.JournalEventRevenueOffset, types.LedgerAccountDeferredRevenue, types.LedgerAccountUnbilledReceivable, toOffset),
	}
	// Billed ahead and fully earned with nothing in unbilled: unbilled would rise and fall by the same amount, so one
	// entry instead. e.g. prepaid Jan 31: revenue_earned Dr deferred 100 / Cr revenue 100
	if toOffset.Equal(toRecognize) && recognized.Equal(offset) {
		entries = []*journal.Entry{
			entry(types.JournalEventRevenueEarned, types.LedgerAccountDeferredRevenue, types.LedgerAccountRevenue, toRecognize),
		}
	}

	// Zero amounts leave no lines.
	var posted []*journal.Entry
	for _, e := range entries {
		if len(e.Lines()) > 0 {
			posted = append(posted, e)
		}
	}
	return posted
}

// Builder copies an existing performance obligation and applies field updates to the copy.
type Builder struct {
	pob PerformanceObligation
}

// NewBuilder returns a builder seeded from p; a nil p starts empty.
func NewBuilder(p *PerformanceObligation) *Builder {
	b := &Builder{}
	if p != nil {
		b.pob = *p
	}
	return b
}

func (b *Builder) WithID(id string) *Builder {
	b.pob.id = id
	return b
}

func (b *Builder) WithContractID(contractID string) *Builder {
	b.pob.contractID = contractID
	return b
}

func (b *Builder) WithProductID(productID string) *Builder {
	b.pob.productID = productID
	return b
}

func (b *Builder) WithAllocatedAmount(allocatedAmount decimal.Decimal) *Builder {
	b.pob.allocatedAmount = allocatedAmount
	return b
}

func (b *Builder) WithName(name string) *Builder {
	b.pob.name = name
	return b
}

func (b *Builder) WithRecognitionMethod(recognitionMethod types.RecognitionMethod) *Builder {
	b.pob.recognitionMethod = recognitionMethod
	return b
}

func (b *Builder) WithAmortizationMethod(amortizationMethod types.AmortizationMethod) *Builder {
	b.pob.amortizationMethod = amortizationMethod
	return b
}

func (b *Builder) WithServiceStart(serviceStart time.Time) *Builder {
	b.pob.serviceStart = serviceStart
	return b
}

func (b *Builder) WithServiceEnd(serviceEnd *time.Time) *Builder {
	b.pob.serviceEnd = serviceEnd
	return b
}

func (b *Builder) WithPOBStatus(pobStatus types.PerformanceObligationStatus) *Builder {
	b.pob.pobStatus = pobStatus
	return b
}

func (b *Builder) WithStatus(status types.Status) *Builder {
	b.pob.status = status
	return b
}

func (b *Builder) WithCreatedAt(createdAt time.Time) *Builder {
	b.pob.createdAt = createdAt
	return b
}

func (b *Builder) WithUpdatedAt(updatedAt time.Time) *Builder {
	b.pob.updatedAt = updatedAt
	return b
}

func (b *Builder) Build() *PerformanceObligation {
	p := b.pob
	return &p
}
