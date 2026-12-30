-- migrate:up transaction:false
-- Playbooks are listed and matched in position order within their use case.
-- statement_timeout must be 0; a killed build leaves an INVALID index.
-- On "relation already exists": DROP INDEX CONCURRENTLY IF EXISTS idx_wf_def_usecase_order;
CREATE INDEX CONCURRENTLY idx_wf_def_usecase_order
  ON workflow_definitions (tenant_id, environment_id, workflow_use_case, position);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_wf_def_usecase_order;
