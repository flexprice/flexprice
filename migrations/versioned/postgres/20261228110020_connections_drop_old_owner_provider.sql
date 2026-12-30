-- migrate:up transaction:false
--
-- Drop the old owner index, which also counted Nylas mailboxes.
--
-- CONCURRENTLY: a plain DROP INDEX takes ACCESS EXCLUSIVE and queues every query behind it.
-- IF EXISTS: a re-run after it already ran is a no-op.

DROP INDEX CONCURRENTLY IF EXISTS idx_connections_owner_provider_old;


-- migrate:down transaction:false
--
-- Rebuild the old index before 20261222110010's down drops the new one, so connections never
-- lose their one-per-owner rule. It cannot be built while an owner has several published Nylas
-- mailboxes: the rollback then stops here with the new index still enforcing the rule.
-- Archive the extra mailboxes before retrying.
--
-- statement_timeout must be 0: a killed or failed build leaves an INVALID index holding the name.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first confirm it is invalid and drop it:
--   SELECT indisvalid FROM pg_index WHERE indexrelid = 'idx_connections_owner_provider_old'::regclass;
--   DROP INDEX CONCURRENTLY IF EXISTS idx_connections_owner_provider_old;

CREATE UNIQUE INDEX CONCURRENTLY idx_connections_owner_provider_old
  ON connections (tenant_id, environment_id, billing_entity_id, provider_type)
  WHERE (((status)::text = 'published'::text) AND (billing_entity_id IS NOT NULL));
