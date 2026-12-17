-- 0002: durable retry of recovery ("resolved") notices.
--
-- recovery_notified_at is set once a recovery notice for the finding was delivered.
-- Resolved findings that were notified as open (notify_count > 0) and still have a
-- NULL recovery_notified_at are "pending recoveries": the runner re-offers them to
-- the incident tracker on every tick until delivery succeeds or they age out.
ALTER TABLE recon_findings ADD COLUMN IF NOT EXISTS recovery_notified_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_recon_findings_pending_recovery
    ON recon_findings (check_name, resolved_at)
    WHERE state = 'resolved' AND notify_count > 0 AND recovery_notified_at IS NULL;
