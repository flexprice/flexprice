-- migrate:up transaction:false
-- One locked catch-all per use case and environment; a concurrent lazy seed loses on this index and reads the winner.
-- statement_timeout must be 0; a killed build leaves an INVALID index.
-- On "relation already exists": DROP INDEX CONCURRENTLY IF EXISTS idx_wf_def_default_once;
CREATE UNIQUE INDEX CONCURRENTLY idx_wf_def_default_once
  ON workflow_definitions (tenant_id, environment_id, workflow_use_case)
  WHERE is_default;

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_wf_def_default_once;
