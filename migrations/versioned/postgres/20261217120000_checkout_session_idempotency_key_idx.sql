-- migrate:up transaction:false
-- Backs the idempotency check a checkout runs before it drafts an invoice or a payment:
-- a key stays spent once its session is terminal. The unique index only holds active
-- sessions, so without this the lookup scans the session history.
--
-- statement_timeout must be 0 on the connection; a build killed by a timeout leaves an
-- INVALID index behind. No IF NOT EXISTS, so a retry after such a failure fails loudly.
-- Check for one first:
--   SELECT indexrelid::regclass FROM pg_index WHERE NOT indisvalid;
CREATE INDEX CONCURRENTLY idx_checkout_session_idempotency_key ON checkout_sessions (tenant_id, environment_id, idempotency_key) WHERE (idempotency_key IS NOT NULL);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_checkout_session_idempotency_key;
