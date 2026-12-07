-- migrate:up
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "contracts" ADD COLUMN IF NOT EXISTS "name" character varying NOT NULL DEFAULT '';

-- migrate:down
SET lock_timeout = '3s';
SET statement_timeout = '30s';

ALTER TABLE "contracts" DROP COLUMN IF EXISTS "name";
