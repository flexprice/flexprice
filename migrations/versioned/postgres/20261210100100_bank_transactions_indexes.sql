-- migrate:up transaction:false
-- payments is large, so its index builds CONCURRENTLY outside a transaction; statement_timeout must be 0.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_payment_tenant_env_bank_transaction
  ON payments (tenant_id, environment_id, bank_transaction_id) WHERE (bank_transaction_id IS NOT NULL);

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS idx_payment_tenant_env_bank_transaction;
