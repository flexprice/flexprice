-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

-- The reviewer's changes to the extracted terms, and the contract's name.
ALTER TABLE "contracts" ADD COLUMN IF NOT EXISTS "review" jsonb NULL;
ALTER TABLE "contracts" ADD COLUMN IF NOT EXISTS "name" character varying NOT NULL DEFAULT '';

-- migrate:down
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "contracts" DROP COLUMN IF EXISTS "name";
ALTER TABLE "contracts" DROP COLUMN IF EXISTS "review";
