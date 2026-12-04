package ent

import (
	"context"
	"encoding/json"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/postgres"
)

type automationCustomerRepository struct{ r *automationRepository }

// NewAutomationCustomerRepository supplies scoped customer facts to the same engine.
func NewAutomationCustomerRepository(db postgres.IClient) automation.ResourceRepository {
	return &automationCustomerRepository{r: &automationRepository{db: db}}
}

const automationCustomerFacts = `SELECT json_build_object('id',c.id,'customer_id',c.id,'anchor',c.created_at,'facts',json_build_object('status',c.status,'customer.segment',COALESCE(c.metadata->>'segment',''),'external_id',c.external_id)) FROM customers c WHERE c.tenant_id=$1 AND c.environment_id=$2 AND c.status='published'`

func (r *automationCustomerRepository) Candidates(ctx context.Context, after string, limit int) ([]automation.Resource, error) {
	rows, err := r.r.query(ctx, automationCustomerFacts+` AND c.id>$3 ORDER BY c.id LIMIT $4`, after, limit)
	if err != nil {
		return nil, err
	}
	out := []automation.Resource{}
	for _, b := range rows {
		var resource automation.Resource
		if err := json.Unmarshal(b, &resource); err != nil {
			return nil, err
		}
		out = append(out, resource)
	}
	return out, nil
}
func (r *automationCustomerRepository) Load(ctx context.Context, id string) (automation.Resource, bool, error) {
	rows, err := r.r.query(ctx, automationCustomerFacts+` AND c.id=$3`, id)
	var resource automation.Resource
	if err != nil || len(rows) == 0 {
		return resource, false, err
	}
	err = json.Unmarshal(rows[0], &resource)
	return resource, err == nil, err
}
