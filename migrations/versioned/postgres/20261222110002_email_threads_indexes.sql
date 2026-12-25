-- migrate:up
--
-- email_threads is new and empty (20261222110001), so plain (non-concurrent) index builds are instant.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

-- An entity's conversations. It has few, so they are sorted after the lookup.
CREATE INDEX IF NOT EXISTS "idx_email_threads_entity"
  ON "email_threads" ("tenant_id", "environment_id", "entity_type", "entity_id");

-- One row per provider thread in a mailbox, so a replayed webhook finds the existing thread.
CREATE UNIQUE INDEX IF NOT EXISTS "idx_email_threads_provider_thread"
  ON "email_threads" ("tenant_id", "environment_id", "connection_id", "provider_thread_id")
  WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text);


-- migrate:down

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DROP INDEX IF EXISTS "idx_email_threads_provider_thread";
DROP INDEX IF EXISTS "idx_email_threads_entity";
