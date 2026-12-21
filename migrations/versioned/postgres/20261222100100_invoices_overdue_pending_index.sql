-- migrate:up transaction:false
-- The overdue detector reads finalized invoices not yet marked overdue by due date, across tenants.
-- statement_timeout must be 0; a killed build leaves an INVALID index.
-- On "relation already exists": DROP INDEX CONCURRENTLY IF EXISTS idx_invoices_overdue_pending;
CREATE INDEX CONCURRENTLY idx_invoices_overdue_pending
  ON invoices (due_date)
  WHERE (((status)::text = 'published'::text) AND ((invoice_status)::text = 'FINALIZED'::text) AND (overdue_at IS NULL));

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_invoices_overdue_pending;
