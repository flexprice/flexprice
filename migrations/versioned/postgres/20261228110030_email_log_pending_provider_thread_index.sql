-- migrate:up transaction:false
--
-- When an email is sent but its provider thread could not be recorded, its
-- pending_provider_thread_id is set. A later reply finds that email through this index.
-- The column is rarely set and cleared on recovery, so the index stays tiny.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_pending_provider_thread;
-- If the build finished but the version was not recorded, keep the index: when
--   SELECT indisvalid, pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid = 'idx_email_log_pending_provider_thread'::regclass;
-- shows it valid and matching the statement below, record the version instead of dropping it:
--   INSERT INTO schema_migrations (version) VALUES ('20261222110030');

CREATE INDEX CONCURRENTLY idx_email_log_pending_provider_thread
  ON email_logs (tenant_id, environment_id, pending_provider_thread_id)
  WHERE (pending_provider_thread_id IS NOT NULL);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_pending_provider_thread;
