-- migrate:up
-- How each bank line reached flexprice; every line so far came from a statement upload, so the default fills them.
SET LOCAL lock_timeout = '5s';
ALTER TABLE "bank_transactions" ADD COLUMN IF NOT EXISTS "source" varchar(30) NOT NULL DEFAULT 'statement_upload';

-- migrate:down
SET LOCAL lock_timeout = '5s';
ALTER TABLE "bank_transactions" DROP COLUMN IF EXISTS "source";
