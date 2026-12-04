-- migrate:up
ALTER TABLE automation_actions ADD COLUMN config jsonb;

-- migrate:down
-- Forward-only: persisted action configuration must be preserved.
