-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

-- Lifecycle of a journal entry: preview (open month), draft (ended month) or finalized (closed period).
ALTER TABLE "journal_entries" ADD COLUMN IF NOT EXISTS "entry_status" character varying(20) NOT NULL DEFAULT 'draft';

-- migrate:down
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "journal_entries" DROP COLUMN IF EXISTS "entry_status";
