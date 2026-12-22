-- migrate:up transaction:false
--
-- A dunning thread's timeline: its messages in sent order.
-- Only thread rows are indexed, so it stays small.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_thread_sent_at;

CREATE INDEX CONCURRENTLY idx_email_log_thread_sent_at
  ON email_logs (tenant_id, environment_id, email_thread_id, sent_at)
  WHERE (email_thread_id IS NOT NULL);


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_email_log_thread_sent_at;
