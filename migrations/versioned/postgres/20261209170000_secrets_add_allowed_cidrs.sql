-- migrate:up
-- NULL allows every source IP.
SET lock_timeout = '3s';
ALTER TABLE IF EXISTS "secrets" ADD COLUMN IF NOT EXISTS "allowed_cidrs" jsonb NULL;

-- migrate:down
SET lock_timeout = '3s';
ALTER TABLE IF EXISTS "secrets" DROP COLUMN IF EXISTS "allowed_cidrs";
