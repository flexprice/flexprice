-- migrate:up transaction:false
-- Plan price sync looks up a subscription's marked-up price by the plan price it was computed from.
-- statement_timeout must be 0; a killed build leaves an INVALID index.
-- On "relation already exists": DROP INDEX CONCURRENTLY IF EXISTS price_tenant_id_environment_id_entity_id_overridden_price_id;
CREATE INDEX CONCURRENTLY IF NOT EXISTS price_tenant_id_environment_id_entity_id_overridden_price_id
  ON prices (tenant_id, environment_id, entity_id, overridden_price_id)
  WHERE (((status)::text = 'published'::text) AND ((entity_type)::text = 'SUBSCRIPTION'::text) AND (overridden_price_id IS NOT NULL));

-- migrate:down transaction:false
DROP INDEX CONCURRENTLY IF EXISTS price_tenant_id_environment_id_entity_id_overridden_price_id;
