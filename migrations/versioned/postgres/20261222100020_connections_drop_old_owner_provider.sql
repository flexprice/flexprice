-- migrate:up transaction:false
--
-- Drop the old owner index, which also counted Nylas mailboxes.
--
-- CONCURRENTLY: a plain DROP INDEX takes ACCESS EXCLUSIVE and queues every query behind it.
-- IF EXISTS: a re-run after it already ran is a no-op.

DROP INDEX CONCURRENTLY IF EXISTS idx_connections_owner_provider_old;


-- migrate:down transaction:false
--
-- Not recreated: once an owner has several Nylas mailboxes, it cannot be built.
-- To restore it, archive the extra mailboxes, then run this by hand, off the deploy path:
--
--   CREATE UNIQUE INDEX CONCURRENTLY idx_connections_owner_provider_old
--     ON connections (tenant_id, environment_id, billing_entity_id, provider_type)
--     WHERE (((status)::text = 'published'::text) AND (billing_entity_id IS NOT NULL));
