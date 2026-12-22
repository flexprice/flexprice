-- migrate:up transaction:false
--
-- One email_logs row per provider message in a dunning thread, so a webhook delivered
-- twice records the message once. Only thread rows are indexed.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_thread_provider_message;
-- If the build finished but the version was not recorded, keep the index: when
--   SELECT indisvalid, pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid = 'idx_email_log_thread_provider_message'::regclass;
-- shows it valid and matching the statement below, record the version instead of dropping it:
--   INSERT INTO schema_migrations (version) VALUES ('20261222100040');

CREATE UNIQUE INDEX CONCURRENTLY idx_email_log_thread_provider_message
  ON email_logs (email_thread_id, provider_message_id)
  WHERE ((email_thread_id IS NOT NULL) AND (provider_message_id IS NOT NULL));


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_thread_provider_message;
