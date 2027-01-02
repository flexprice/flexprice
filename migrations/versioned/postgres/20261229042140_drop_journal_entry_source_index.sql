-- migrate:up transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_journal_entry_source;


-- migrate:down transaction:false

CREATE INDEX CONCURRENTLY idx_journal_entry_source
  ON journal_entries (tenant_id, environment_id, source_entity_type, source_entity_id);
