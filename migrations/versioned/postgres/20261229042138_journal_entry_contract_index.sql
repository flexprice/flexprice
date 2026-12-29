-- migrate:up transaction:false
--
-- One contract's entries, read each time its revenue is posted.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_journal_entry_contract;

CREATE INDEX CONCURRENTLY idx_journal_entry_contract
  ON journal_entries (tenant_id, environment_id, contract_id)
  WHERE (contract_id IS NOT NULL);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_journal_entry_contract;
