-- migrate:up
--
-- email_threads: one row per provider conversation about an entity.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

CREATE TABLE IF NOT EXISTS "email_threads" (
  -- Base columns
  "id"                 varchar(50)  NOT NULL,
  "tenant_id"          varchar(50)  NOT NULL,
  "status"             varchar(20)  NOT NULL DEFAULT 'published',
  "created_at"         timestamptz  NOT NULL,
  "updated_at"         timestamptz  NOT NULL,
  "created_by"         varchar      NULL,
  "updated_by"         varchar      NULL,
  "environment_id"     varchar(50)  NULL     DEFAULT '',

  -- What the conversation is about (today always an invoice)
  "entity_type"        varchar(50)  NOT NULL,
  "entity_id"          varchar(50)  NOT NULL,

  -- Where it lives: the connected mailbox and the provider's own thread id
  "connection_id"      varchar(50)  NULL,
  -- The email provider (types.EmailProvider); today always 'nylas'
  "provider"           varchar(30)  NOT NULL,
  "provider_thread_id" varchar(255) NOT NULL,
  "subject"            text         NULL,

  -- Conversation state
  -- 'open', or 'closed' once the invoice is paid (types.EmailThreadStatus); a closed thread still records messages
  "thread_status"      varchar(30)  NOT NULL DEFAULT 'open',
  "last_message_at"    timestamptz  NULL,
  "awaiting_reply"     boolean      NOT NULL DEFAULT false,
  "last_exchange_at"   timestamptz  NULL,

  CONSTRAINT "email_threads_pkey" PRIMARY KEY ("id")
);


-- migrate:down
--
-- Destructive once conversations are stored: threads are dropped. Export them before rolling back.

SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';

DROP TABLE IF EXISTS "email_threads";
