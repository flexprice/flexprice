ALTER TABLE journal_entries
    ADD COLUMN IF NOT EXISTS entry_status varchar(20) NOT NULL DEFAULT 'draft';

CREATE INDEX IF NOT EXISTS idx_journal_entry_status
    ON journal_entries (tenant_id, environment_id, entry_status);
