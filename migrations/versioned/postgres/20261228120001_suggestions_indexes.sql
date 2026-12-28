-- migrate:up
--
-- suggestions is new and empty (20261223100000), so plain (non-concurrent) index builds are instant.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

-- Each message is read once per suggestion type: a redelivered webhook or a retried workflow adds no second row.
CREATE UNIQUE INDEX IF NOT EXISTS "idx_suggestions_source_message"
  ON "suggestions" ("tenant_id", "environment_id", "source_email_log_id", "suggestion_type")
  WHERE ((source_email_log_id IS NOT NULL) AND ((status)::text = 'published'::text));

-- An invoice's suggestions by review status: the Replies tab, the board and supersede.
CREATE INDEX IF NOT EXISTS "idx_suggestions_entity_review"
  ON "suggestions" ("tenant_id", "environment_id", "entity_type", "entity_id", "review_status");


-- migrate:down

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DROP INDEX IF EXISTS "idx_suggestions_entity_review";
DROP INDEX IF EXISTS "idx_suggestions_source_message";
