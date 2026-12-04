-- migrate:up
-- Preserve currently available metadata before moving ownership to revisions.
ALTER TABLE automation_revisions ADD COLUMN name character varying, ADD COLUMN description character varying, ADD COLUMN priority bigint NOT NULL DEFAULT 0;
UPDATE automation_revisions r SET name=a.name,description=a.description,priority=a.priority FROM automations a WHERE r.tenant_id=a.tenant_id AND r.environment_id=a.environment_id AND r.automation_id=a.id;
ALTER TABLE automation_revisions ALTER COLUMN name SET NOT NULL;
ALTER TABLE automations DROP COLUMN name, DROP COLUMN description, DROP COLUMN priority;
UPDATE automations SET published_revision_id=NULL WHERE published_revision_id='';
ALTER TABLE automation_action_executions ADD COLUMN revision_id character varying;
UPDATE automation_action_executions x SET revision_id=e.revision_id FROM automation_executions e WHERE x.tenant_id=e.tenant_id AND x.environment_id=e.environment_id AND x.execution_id=e.id;
ALTER TABLE automation_action_executions ALTER COLUMN revision_id SET NOT NULL;
CREATE UNIQUE INDEX uq_action_revision_owner ON automation_actions(tenant_id,environment_id,automation_id,revision_id,id);
CREATE UNIQUE INDEX uq_execution_revision_owner ON automation_executions(tenant_id,environment_id,automation_id,revision_id,id);
CREATE UNIQUE INDEX uq_execution_automation_owner ON automation_executions(tenant_id,environment_id,automation_id,id);
CREATE UNIQUE INDEX uq_trigger_revision ON automation_triggers(tenant_id,environment_id,revision_id);
CREATE INDEX idx_automation_state ON automations(tenant_id,environment_id,state,id);
CREATE INDEX idx_outbox_recovery ON automation_outbox(tenant_id,environment_id,updated_at,id);
CREATE INDEX idx_event_cursor ON automation_execution_events(tenant_id,environment_id,execution_id,id);
ALTER TABLE automation_email_configs DROP CONSTRAINT fk_email_action;
ALTER TABLE automation_email_configs ADD CONSTRAINT fk_email_action FOREIGN KEY(tenant_id,environment_id,automation_id,revision_id,action_id) REFERENCES automation_actions(tenant_id,environment_id,automation_id,revision_id,id);
ALTER TABLE automation_action_executions DROP CONSTRAINT fk_execution_action, DROP CONSTRAINT fk_action_executions_execution;
ALTER TABLE automation_action_executions ADD CONSTRAINT fk_execution_action FOREIGN KEY(tenant_id,environment_id,automation_id,revision_id,action_id) REFERENCES automation_actions(tenant_id,environment_id,automation_id,revision_id,id);
ALTER TABLE automation_action_executions ADD CONSTRAINT fk_action_executions_execution FOREIGN KEY(tenant_id,environment_id,automation_id,revision_id,execution_id) REFERENCES automation_executions(tenant_id,environment_id,automation_id,revision_id,id);
ALTER TABLE automation_execution_events DROP CONSTRAINT fk_execution_events_execution;
ALTER TABLE automation_execution_events ADD CONSTRAINT fk_execution_events_execution FOREIGN KEY(tenant_id,environment_id,automation_id,execution_id) REFERENCES automation_executions(tenant_id,environment_id,automation_id,id);
ALTER TABLE automation_outbox DROP CONSTRAINT fk_outbox_execution;
ALTER TABLE automation_outbox ADD CONSTRAINT fk_outbox_execution FOREIGN KEY(tenant_id,environment_id,automation_id,execution_id) REFERENCES automation_executions(tenant_id,environment_id,automation_id,id);
ALTER TABLE automation_resource_claims DROP CONSTRAINT fk_resource_claims_execution;
ALTER TABLE automation_resource_claims ADD CONSTRAINT fk_resource_claims_execution FOREIGN KEY(tenant_id,environment_id,automation_id,execution_id) REFERENCES automation_executions(tenant_id,environment_id,automation_id,id);
ALTER TABLE automations ADD CONSTRAINT fk_published_revision FOREIGN KEY(tenant_id,environment_id,id,published_revision_id) REFERENCES automation_revisions(tenant_id,environment_id,automation_id,id);

ALTER TABLE automations ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_revisions ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_triggers ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_conditions ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_actions ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_email_configs ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_executions ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_action_executions ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_execution_events ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_outbox ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;
ALTER TABLE automation_resource_claims ALTER COLUMN environment_id DROP DEFAULT, ALTER COLUMN environment_id SET NOT NULL;

CREATE FUNCTION automation_check_published_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE revision text; owner text; revision_state text;
BEGIN
 IF TG_TABLE_NAME='automations' THEN
  revision:=NEW.published_revision_id; owner:=NEW.id;
  IF NEW.state='active' AND revision IS NULL THEN RAISE EXCEPTION 'active automation requires a published revision' USING ERRCODE='23514'; END IF;
 ELSE revision:=NEW.revision_id; owner:=NEW.automation_id;
 END IF;
 IF revision IS NOT NULL THEN
  SELECT state INTO revision_state FROM automation_revisions WHERE tenant_id=NEW.tenant_id AND environment_id=NEW.environment_id AND automation_id=owner AND id=revision;
  IF revision_state IS DISTINCT FROM 'published' THEN RAISE EXCEPTION 'execution/publication requires a published revision of its automation' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER automation_publication_guard BEFORE INSERT OR UPDATE OF published_revision_id,state ON automations FOR EACH ROW EXECUTE FUNCTION automation_check_published_revision();
CREATE TRIGGER automation_execution_revision_guard BEFORE INSERT OR UPDATE OF revision_id,automation_id ON automation_executions FOR EACH ROW EXECUTE FUNCTION automation_check_published_revision();

CREATE FUNCTION automation_preserve_published_configuration() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE revision_state text;
BEGIN
 IF TG_TABLE_NAME='automation_revisions' THEN
  IF OLD.state='published' AND NEW IS DISTINCT FROM OLD THEN RAISE EXCEPTION 'published revision is immutable' USING ERRCODE='23514'; END IF;
 ELSE
  SELECT state INTO revision_state FROM automation_revisions WHERE tenant_id=OLD.tenant_id AND environment_id=OLD.environment_id AND automation_id=OLD.automation_id AND id=OLD.revision_id;
  IF revision_state='published' AND (to_jsonb(NEW)-'updated_at'-'next_evaluation_at') IS DISTINCT FROM (to_jsonb(OLD)-'updated_at'-'next_evaluation_at') THEN RAISE EXCEPTION 'published component is immutable' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER automation_revision_immutable BEFORE UPDATE ON automation_revisions FOR EACH ROW EXECUTE FUNCTION automation_preserve_published_configuration();
CREATE TRIGGER automation_trigger_immutable BEFORE UPDATE ON automation_triggers FOR EACH ROW EXECUTE FUNCTION automation_preserve_published_configuration();
CREATE TRIGGER automation_condition_immutable BEFORE UPDATE ON automation_conditions FOR EACH ROW EXECUTE FUNCTION automation_preserve_published_configuration();
CREATE TRIGGER automation_action_immutable BEFORE UPDATE ON automation_actions FOR EACH ROW EXECUTE FUNCTION automation_preserve_published_configuration();
CREATE TRIGGER automation_email_immutable BEFORE UPDATE ON automation_email_configs FOR EACH ROW EXECUTE FUNCTION automation_preserve_published_configuration();

-- migrate:down
-- Forward-only: revision snapshots and execution references must be preserved.
