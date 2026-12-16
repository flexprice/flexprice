package arrfact

import (
	"github.com/flexprice/flexprice/ent"
	domainARRFact "github.com/flexprice/flexprice/internal/domain/arrfact"
	"github.com/samber/lo"
)

// FromEnt maps an arr_facts row to the domain ARRFact.
func FromEnt(e *ent.ArrFact) *domainARRFact.ARRFact {
	if e == nil {
		return nil
	}
	return domainARRFact.NewBuilder(nil).
		WithID(e.ID).
		WithTenantID(e.TenantID).
		WithEnvironmentID(e.EnvironmentID).
		WithCustomerID(e.CustomerID).
		WithSubscriptionID(e.SubscriptionID).
		WithPlanID(e.PlanID).
		WithProductID(e.ProductID).
		WithLineType(e.LineType).
		WithLineID(e.LineID).
		WithSegStart(e.SegStart).
		WithSegEnd(e.SegEnd).
		WithCurrency(e.Currency).
		WithGrossARR(e.GrossArr).
		WithDiscountARR(e.DiscountArr).
		Build()
}

func FromEntList(ents []*ent.ArrFact) []*domainARRFact.ARRFact {
	return lo.Map(ents, func(e *ent.ArrFact, _ int) *domainARRFact.ARRFact {
		return FromEnt(e)
	})
}
