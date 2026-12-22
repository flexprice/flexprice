-- migrate:up transaction:false
-- The per-owner provider index now leaves Nylas out, so one billing owner can connect several mailboxes. The old
-- index, renamed by 20261222100000, keeps enforcing until 20261222100020 drops it. statement_timeout must be 0: a
-- killed build leaves an INVALID index. No IF NOT EXISTS, so a retry fails loudly: drop the INVALID index first.
CREATE UNIQUE INDEX CONCURRENTLY idx_connections_owner_provider
  ON connections (tenant_id, environment_id, billing_entity_id, provider_type)
  WHERE (((status)::text = 'published'::text) AND (billing_entity_id IS NOT NULL) AND ((provider_type)::text <> 'nylas'::text));

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_connections_owner_provider;
