-- migrate:up
CREATE TABLE IF NOT EXISTS "email_messages" (
  "id" varchar(50) NOT NULL,
  "tenant_id" varchar(50) NOT NULL,
  "status" varchar(20) NOT NULL DEFAULT 'published',
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "created_by" varchar NULL,
  "updated_by" varchar NULL,
  "environment_id" varchar(50) NULL DEFAULT '',
  "thread_id" varchar(50) NOT NULL,
  "direction" varchar(20) NOT NULL,
  "provider_message_id" varchar(255) NULL,
  "from_address" varchar(320) NOT NULL,
  "from_name" varchar(320) NULL,
  "to_addresses" jsonb NOT NULL,
  "subject" text NULL,
  "body_text" text NULL,
  "attachments" jsonb NULL,
  "sent_at" timestamptz NOT NULL,
  CONSTRAINT "email_messages_pkey" PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS "idx_email_messages_thread_sent_at" ON "email_messages" ("tenant_id", "environment_id", "thread_id", "sent_at");
CREATE UNIQUE INDEX IF NOT EXISTS "idx_email_messages_thread_provider_message" ON "email_messages" ("thread_id", "provider_message_id") WHERE provider_message_id IS NOT NULL;

-- migrate:down
DROP TABLE IF EXISTS "email_messages";
