-- migrate:up transaction:false
-- Step 1 of 3. Build the per-owner provider index that leaves Nylas out, so one billing owner can connect several
-- mailboxes (one connection per mailbox). Built under a temporary name so the old index keeps enforcing throughout.
--
-- statement_timeout must be 0 on the connection: a build killed by a timeout leaves an INVALID index behind.
-- Deliberately no IF NOT EXISTS, so a retry after a failed build fails loudly; clear it first with
--   DROP INDEX CONCURRENTLY IF EXISTS idx_connections_owner_provider_v2;
CREATE UNIQUE INDEX CONCURRENTLY idx_connections_owner_provider_v2
  ON connections (tenant_id, environment_id, billing_entity_id, provider_type)
  WHERE (((status)::text = 'published'::text) AND (billing_entity_id IS NOT NULL) AND ((provider_type)::text <> 'nylas'::text));

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_connections_owner_provider_v2;
