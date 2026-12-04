package ent

import (
	"context"
	"encoding/json"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/postgres"
)

type automationInvoiceRepository struct{ r *automationRepository }

// NewAutomationInvoiceRepository provides invoice facts for the first engine resource adapter.
func NewAutomationInvoiceRepository(db postgres.IClient) automation.ResourceRepository {
	return &automationInvoiceRepository{&automationRepository{db: db}}
}

const automationInvoiceFacts = `SELECT json_build_object('id',i.id,'customer_id',i.customer_id,'anchor',i.due_date,'facts',json_build_object('status',i.invoice_status,'remaining_balance',i.amount_remaining::text,'currency',lower(i.currency),'customer.segment',COALESCE(c.metadata->>'segment',''))) FROM invoices i LEFT JOIN customers c ON c.id=i.customer_id AND c.tenant_id=i.tenant_id AND c.environment_id=i.environment_id WHERE i.tenant_id=$1 AND i.environment_id=$2 AND i.status='published' AND i.invoice_status='FINALIZED' AND i.payment_status NOT IN ('SUCCEEDED','OVERPAID') AND i.amount_remaining>0 AND i.due_date IS NOT NULL`

func (r *automationInvoiceRepository) Candidates(ctx context.Context, after string, limit int) ([]automation.Resource, error) {
	rows, err := r.r.query(ctx, automationInvoiceFacts+` AND NOT EXISTS (SELECT 1 FROM collection_playbook_runs r WHERE r.tenant_id=i.tenant_id AND r.environment_id=i.environment_id AND r.invoice_id=i.id AND r.status='published') AND i.id>$3 ORDER BY i.id LIMIT $4`, after, limit)
	out := []automation.Resource{}
	for _, b := range rows {
		var x automation.Resource
		if e := json.Unmarshal(b, &x); e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	return out, err
}
func (r *automationInvoiceRepository) Load(ctx context.Context, id string) (automation.Resource, bool, error) {
	rows, err := r.r.query(ctx, automationInvoiceFacts+` AND i.id=$3`, id)
	var out automation.Resource
	if err != nil || len(rows) == 0 {
		return out, false, err
	}
	err = json.Unmarshal(rows[0], &out)
	return out, err == nil, err
}
