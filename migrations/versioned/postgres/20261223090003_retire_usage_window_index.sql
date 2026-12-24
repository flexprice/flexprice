-- migrate:up transaction:false
DROP INDEX CONCURRENTLY IF EXISTS usagerecord_tenant_id_environm_38da5f8421b6cb22df743efecaf2b39d;

-- migrate:down transaction:false
-- Multiple daily increases cannot be represented by the original unique index.
