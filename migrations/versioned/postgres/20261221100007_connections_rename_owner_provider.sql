-- migrate:up
-- Step 3 of 3. Restore the Ent name. ALTER INDEX ... RENAME is metadata-only and instant, but still takes
-- ACCESS EXCLUSIVE briefly.
SET lock_timeout = '3s';
ALTER INDEX idx_connections_owner_provider_v2 RENAME TO idx_connections_owner_provider;

-- migrate:down
SET lock_timeout = '3s';
ALTER INDEX idx_connections_owner_provider RENAME TO idx_connections_owner_provider_v2;
