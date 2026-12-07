-- migrate:up transaction:false
-- Reports and reruns filter journal entries by their lifecycle status.
-- statement_timeout must be 0; a killed build leaves an INVALID index.
-- On "relation already exists": DROP INDEX CONCURRENTLY IF EXISTS idx_journal_entry_status;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_journal_entry_status
  ON journal_entries (tenant_id, environment_id, entry_status);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_journal_entry_status;
