-- migrate:up transaction:false
--
-- One document's entries, by its ID alone or by ID and type. Replaces idx_journal_entry_source, which led with the type.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_journal_entry_source_id;

CREATE INDEX CONCURRENTLY idx_journal_entry_source_id
  ON journal_entries (tenant_id, environment_id, source_entity_id, source_entity_type);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_journal_entry_source_id;
