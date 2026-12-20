-- migrate:up
DROP INDEX IF EXISTS "idx_connections_owner_provider";
CREATE UNIQUE INDEX "idx_connections_owner_provider" ON "connections" ("tenant_id", "environment_id", "billing_entity_id", "provider_type") WHERE (((status)::text = 'published'::text) AND (billing_entity_id IS NOT NULL) AND ((provider_type)::text <> 'nylas'::text));

-- migrate:down
DROP INDEX IF EXISTS "idx_connections_owner_provider";
CREATE UNIQUE INDEX "idx_connections_owner_provider" ON "connections" ("tenant_id", "environment_id", "billing_entity_id", "provider_type") WHERE (((status)::text = 'published'::text) AND (billing_entity_id IS NOT NULL));
