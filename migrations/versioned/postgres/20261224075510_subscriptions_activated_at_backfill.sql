-- migrate:up transaction:false
-- Dates existing subscriptions that were ever active at their start (or trial end). Invoices are the evidence for
-- incomplete and cancelled ones: an activating invoice was paid, or skipped because nothing was due. A child is
-- billed on its parent's invoice. A cancelled one also started if it had no trial and no opening invoice, since
-- nothing was due then either, or if it was not payment-gated, unless its trial-end invoice went unpaid and it never
-- billed again.
-- Walks ids in batches of 10,000 that commit separately. Only NULL rows are written, so a re-run is safe.
DO $$
DECLARE
  last_id text := '';
  batch_end text;
  previous_lock_timeout text := current_setting('lock_timeout');
BEGIN
  IF to_regclass('subscriptions') IS NULL OR to_regclass('invoices') IS NULL THEN
    RETURN;
  END IF;
  -- Session-level so it holds across the batch commits; a single statement keeps COMMIT legal.
  PERFORM set_config('lock_timeout', '3s', false);
  LOOP
    SELECT max(b.id) INTO batch_end
      FROM (SELECT id FROM "subscriptions" WHERE id > last_id ORDER BY id LIMIT 10000) b;
    EXIT WHEN batch_end IS NULL;

    UPDATE "subscriptions" s
       SET activated_at = GREATEST(s.start_date, s.trial_end)
     WHERE s.id > last_id AND s.id <= batch_end
       AND s.activated_at IS NULL
       AND (
         s.subscription_status IN ('active', 'paused')
         OR (
           s.subscription_status = 'cancelled'
           AND s.payment_behavior NOT IN ('allow_incomplete', 'default_incomplete', 'error_if_incomplete')
           AND (
             s.trial_end IS NULL
             OR (
               s.trial_end <= COALESCE(s.cancel_at, s.cancelled_at, s.updated_at)
               AND (
                 SELECT NOT COALESCE(bool_or(i.billing_reason = 'SUBSCRIPTION_TRIAL_END'), false)
                     OR bool_or(i.billing_reason = 'SUBSCRIPTION_CYCLE')
                   FROM "invoices" i
                  WHERE i.tenant_id = s.tenant_id
                    AND i.environment_id = s.environment_id
                    AND i.subscription_id = ANY (ARRAY[s.id, s.parent_subscription_id])
               )
             )
           )
         )
         OR (
           s.subscription_status IN ('incomplete', 'cancelled')
           AND EXISTS (
             SELECT 1 FROM "invoices" i
              WHERE i.tenant_id = s.tenant_id
                AND i.environment_id = s.environment_id
                AND i.subscription_id = ANY (ARRAY[s.id, s.parent_subscription_id])
                AND i.status = 'published'
                AND (
                  (i.payment_status IN ('SUCCEEDED', 'OVERPAID', 'REFUNDED', 'PARTIALLY_REFUNDED')
                   AND i.billing_reason IN ('SUBSCRIPTION_CREATE', 'SUBSCRIPTION_TRIAL_END', 'SUBSCRIPTION_UPDATE', 'SUBSCRIPTION_CYCLE'))
                  OR (i.invoice_status = 'SKIPPED'
                      AND i.billing_reason IN ('SUBSCRIPTION_CREATE', 'SUBSCRIPTION_TRIAL_END'))
                )
           )
         )
         OR (
           s.subscription_status = 'cancelled'
           AND s.trial_end IS NULL
           AND NOT EXISTS (
             SELECT 1 FROM "invoices" i
              WHERE i.tenant_id = s.tenant_id
                AND i.environment_id = s.environment_id
                AND i.subscription_id = ANY (ARRAY[s.id, s.parent_subscription_id])
                AND i.billing_reason = 'SUBSCRIPTION_CREATE'
           )
         )
       );
    COMMIT;
    last_id := batch_end;
  END LOOP;
  PERFORM set_config('lock_timeout', previous_lock_timeout, false);
END $$;

-- migrate:down transaction:false
-- Data-only; the column drop in the previous file's down block removes the values.
