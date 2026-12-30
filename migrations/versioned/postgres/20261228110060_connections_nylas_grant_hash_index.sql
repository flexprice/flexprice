-- migrate:up transaction:false
--
-- Every Nylas-delivered message, spam included, finds its connection by grant hash
-- before the tenant is known, so these lookups cannot use the tenant-led indexes and
-- scan connections. This partial index covers exactly the published Nylas rows.
-- Ent cannot declare expression indexes, so like other hand-made indexes it lives here only.
--
-- statement_timeout must be 0: a killed CONCURRENTLY build leaves an INVALID index.
-- No IF NOT EXISTS, so a retry fails loudly. To retry, first run:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_connections_nylas_grant_hash;
-- If the build finished but the version was not recorded, keep the index: when
--   SELECT indisvalid, pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid = 'idx_connections_nylas_grant_hash'::regclass;
-- shows it valid and matching the statement below, record the version instead of dropping it:
--   INSERT INTO schema_migrations (version) VALUES ('20261222110060');

CREATE INDEX CONCURRENTLY idx_connections_nylas_grant_hash
  ON connections ((metadata ->> 'grant_hash'::text))
  WHERE (((provider_type)::text = 'nylas'::text) AND ((status)::text = 'published'::text));


-- migrate:down transaction:false

DROP INDEX CONCURRENTLY IF EXISTS idx_connections_nylas_grant_hash;
