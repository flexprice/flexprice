-- migrate:up transaction:false
--
-- A dunning thread's timeline: its messages in sent order.
-- Only thread rows are indexed, so it stays small.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_thread_sent_at;
-- If the build finished but the version was not recorded, keep the index: when
--   SELECT indisvalid, pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid = 'idx_email_log_thread_sent_at'::regclass;
-- shows it valid and matching the statement below, record the version instead of dropping it:
--   INSERT INTO schema_migrations (version) VALUES ('20261222100050');

CREATE INDEX CONCURRENTLY idx_email_log_thread_sent_at
  ON email_logs (tenant_id, environment_id, email_thread_id, sent_at)
  WHERE (email_thread_id IS NOT NULL);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_thread_sent_at;
