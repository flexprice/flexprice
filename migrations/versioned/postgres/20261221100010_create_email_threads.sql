-- migrate:up
CREATE TABLE IF NOT EXISTS "email_threads" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "entity_type" varchar(50) NOT NULL,
  "entity_id" varchar(50) NOT NULL,
  "connection_id" varchar(50) NULL,
  "provider" varchar(30) NOT NULL,
  "provider_thread_id" varchar(255) NOT NULL,
  "subject" text NULL,
  "thread_status" varchar(30) NOT NULL DEFAULT 'open',
  "last_message_at" timestamptz NULL,
  "awaiting_reply" boolean NOT NULL DEFAULT false,
  "last_exchange_at" timestamptz NULL,
  CONSTRAINT "email_threads_pkey" PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS "idx_email_threads_entity_activity" ON "email_threads" ("tenant_id", "environment_id", "entity_type", "entity_id", "last_message_at" DESC);
CREATE UNIQUE INDEX IF NOT EXISTS "idx_email_threads_provider_thread" ON "email_threads" ("tenant_id", "environment_id", "connection_id", "provider_thread_id") WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text);

-- migrate:down
DROP TABLE IF EXISTS "email_threads";
