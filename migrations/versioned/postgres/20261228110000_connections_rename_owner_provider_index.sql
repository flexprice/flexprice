-- migrate:up
--
-- Rename the old connections owner index, so 20261222110010 can build its replacement under the
-- original name. The old index keeps enforcing the rule until 20261222110020 drops it.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('idx_connections_owner_provider') IS NOT NULL
     AND to_regclass('idx_connections_owner_provider_old') IS NULL THEN
    ALTER INDEX idx_connections_owner_provider RENAME TO idx_connections_owner_provider_old;
  END IF;
END $$;


-- migrate:down
--
-- The old index gets its name back once 20261222110020's down has rebuilt it.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DO $$
BEGIN
  IF to_regclass('idx_connections_owner_provider_old') IS NOT NULL
     AND to_regclass('idx_connections_owner_provider') IS NULL THEN
    ALTER INDEX idx_connections_owner_provider_old RENAME TO idx_connections_owner_provider;
  END IF;
END $$;
