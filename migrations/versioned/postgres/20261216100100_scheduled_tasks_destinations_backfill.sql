-- migrate:up
DO $$
BEGIN
  IF to_regclass('scheduled_tasks') IS NOT NULL AND to_regclass('connections') IS NOT NULL THEN
    UPDATE scheduled_tasks st
    SET destinations = jsonb_build_array(jsonb_strip_nulls(jsonb_build_object(
      'connection_id', st.connection_id,
      'bucket', st.job_config->>'bucket', 'region', st.job_config->>'region',
      'key_prefix', st.job_config->>'key_prefix', 'encryption', st.job_config->>'encryption',
      'endpoint_url', st.job_config->>'endpoint_url',
      'use_path_style', COALESCE(st.job_config->>'use_path_style', 'false') = 'true',
      'provider', c.provider_type)))
    FROM connections c
    WHERE c.id = st.connection_id
      AND c.tenant_id = st.tenant_id
      AND c.environment_id = st.environment_id
      AND st.connection_id <> '' AND st.destinations IS NULL
      AND COALESCE(c.sync_config->'storage'->>'is_flexprice_managed', 'false') <> 'true';
  END IF;
END $$;

-- migrate:down
-- keep user-edited destinations
SELECT 1;
