-- migrate:up transaction:false
-- Step 2 of 3. Drop the old index, which also counted Nylas mailboxes, now that idx_connections_owner_provider_v2
-- enforces the rest. CONCURRENTLY: a plain DROP INDEX takes ACCESS EXCLUSIVE and queues every query behind it.
DROP INDEX CONCURRENTLY IF EXISTS idx_connections_owner_provider;

-- migrate:down transaction:false
-- Not recreated automatically: once an owner has several Nylas mailboxes the old index cannot be built.
-- Archive the extra mailboxes, then run by hand, off the deploy path:
--   CREATE UNIQUE INDEX CONCURRENTLY idx_connections_owner_provider
--     ON connections (tenant_id, environment_id, billing_entity_id, provider_type)
--     WHERE (((status)::text = 'published'::text) AND (billing_entity_id IS NOT NULL));
