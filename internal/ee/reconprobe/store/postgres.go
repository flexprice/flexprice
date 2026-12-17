package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
)

// PostgresStore implements ReconStore backed by the dedicated reconprobe Postgres DB.
type PostgresStore struct {
	db *sql.DB
}

// OpenPostgres opens a connection pool to the reconprobe Postgres database.
func OpenPostgres(dsn string, maxOpenConns int) (*PostgresStore, error) {
	if dsn == "" {
		return nil, errors.New("store: postgres dsn is required")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open postgres: %w", err)
	}
	if maxOpenConns <= 0 {
		maxOpenConns = 6
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(min(maxOpenConns, 4))
	db.SetConnMaxLifetime(30 * time.Minute)
	return &PostgresStore{db: db}, nil
}

// NewPostgresStore wraps an existing *sql.DB connection pool.
func NewPostgresStore(db *sql.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *PostgresStore) Close() error {
	return s.db.Close()
}

const migrateAdvisoryLockKey int64 = 0x7265636f6e6d6967 // "reconmig"

// Migrate applies all embedded SQL migrations idempotently using recon_schema_migrations,
// and ensures current + next month evaluation partitions exist. A session-level advisory
// lock serializes concurrent callers across the entire bootstrap sequence.
func (s *PostgresStore) Migrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: acquire migration connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrateAdvisoryLockKey); err != nil {
		return fmt.Errorf("store: acquire migration advisory lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock($1)`, migrateAdvisoryLockKey)
	}()

	const createTracking = `
CREATE TABLE IF NOT EXISTS recon_schema_migrations (
	version    TEXT PRIMARY KEY,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);`
	if _, err := conn.ExecContext(ctx, createTracking); err != nil {
		return fmt.Errorf("store: create migration tracking table: %w", err)
	}

	files, err := EmbeddedMigrations()
	if err != nil {
		return err
	}

	for _, mf := range files {
		var exists bool
		err := conn.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM recon_schema_migrations WHERE version = $1)`, mf.Version,
		).Scan(&exists)
		if err != nil {
			return fmt.Errorf("store: check migration %q: %w", mf.Version, err)
		}
		if exists {
			continue
		}

		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: begin migration %q: %w", mf.Version, err)
		}
		if _, err := tx.ExecContext(ctx, mf.SQL); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: execute migration %q: %w", mf.Version, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO recon_schema_migrations (version) VALUES ($1) ON CONFLICT (version) DO NOTHING`, mf.Version,
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: record migration %q: %w", mf.Version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %q: %w", mf.Version, err)
		}
	}

	if err := ensureMonthlyPartitions(ctx, conn, time.Now().UTC(), 1); err != nil {
		return fmt.Errorf("store: ensure initial partitions: %w", err)
	}
	return nil
}

func (s *PostgresStore) AcquireLease(ctx context.Context, checkName, holderID string, ttl time.Duration, now time.Time) (bool, error) {
	now = now.UTC()
	expiresAt := now.Add(ttl)
	const q = `
INSERT INTO recon_leases (check_name, holder_id, acquired_at, expires_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (check_name) DO UPDATE
	SET holder_id   = EXCLUDED.holder_id,
		acquired_at = EXCLUDED.acquired_at,
		expires_at  = EXCLUDED.expires_at
	WHERE recon_leases.expires_at < $3
	   OR recon_leases.holder_id = EXCLUDED.holder_id
RETURNING holder_id;`

	var got string
	err := s.db.QueryRowContext(ctx, q, checkName, holderID, now, expiresAt).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: acquire lease: %w", err)
	}
	return got == holderID, nil
}

func (s *PostgresStore) ReleaseLease(ctx context.Context, checkName, holderID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM recon_leases WHERE check_name = $1 AND holder_id = $2`,
		checkName, holderID,
	)
	if err != nil {
		return fmt.Errorf("store: release lease: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetWatermark(ctx context.Context, checkName string) (time.Time, bool, error) {
	var ts time.Time
	err := s.db.QueryRowContext(ctx,
		`SELECT cursor_ts FROM recon_watermarks WHERE check_name = $1`, checkName,
	).Scan(&ts)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: get watermark: %w", err)
	}
	return ts.UTC(), true, nil
}

func (s *PostgresStore) ListOpenFindings(ctx context.Context, checkName string) ([]core.Finding, error) {
	return queryOpenFindings(ctx, s.db, checkName)
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryOpenFindings(ctx context.Context, q rowQuerier, checkName string) ([]core.Finding, error) {
	const sqlText = `
SELECT id, check_name, fingerprint, tenant_id, environment_id, customer_id,
       entity_type, entity_id, verdict, severity, failed_hop, lag_ms,
       expected_value, actual_value, drift_value, amount_at_risk, currency,
       chain_json, state, consecutive_hits, first_seen_at, last_seen_at,
       resolved_at, last_notified_at, notify_count, recovery_notified_at
FROM recon_findings
WHERE check_name = $1 AND state = 'open'
ORDER BY first_seen_at ASC, id ASC;`

	rows, err := q.QueryContext(ctx, sqlText, checkName)
	if err != nil {
		return nil, fmt.Errorf("store: list open findings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []core.Finding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate open findings: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) SaveRunAndResults(ctx context.Context, in core.SaveRunInput) (core.SaveRunResult, error) {
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.SaveRunResult{}, fmt.Errorf("store: begin save run tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Fence result writes against the active check lease so a slow/expired runner
	// cannot regress watermarks or overwrite newer finding state.
	if in.LeaseHolderID != "" {
		var held int
		err := tx.QueryRowContext(ctx, `
SELECT 1
FROM recon_leases
WHERE check_name = $1 AND holder_id = $2 AND expires_at >= $3
FOR UPDATE;`,
			in.Run.CheckName, in.LeaseHolderID, now,
		).Scan(&held)
		if errors.Is(err, sql.ErrNoRows) {
			return core.SaveRunResult{}, ErrLeaseLost
		}
		if err != nil {
			return core.SaveRunResult{}, fmt.Errorf("store: verify active lease: %w", err)
		}
	}

	// Track which open entities were explicitly evaluated as OK so we resolve them.
	openByFP := make(map[string]struct{}, len(in.OpenEntities))
	for _, oe := range in.OpenEntities {
		if oe.Fingerprint != "" {
			openByFP[oe.Fingerprint] = struct{}{}
		}
	}
	resolvedFPs := make([]string, 0)
	resolvedFPSet := make(map[string]struct{})

	for _, eval := range in.Evaluations {
		if eval.Verdict == core.VerdictOK {
			if eval.Fingerprint != "" {
				if _, isOpen := openByFP[eval.Fingerprint]; isOpen {
					if _, seen := resolvedFPSet[eval.Fingerprint]; !seen {
						resolvedFPSet[eval.Fingerprint] = struct{}{}
						resolvedFPs = append(resolvedFPs, eval.Fingerprint)
					}
				}
			}
		}

		// 1. Append evaluation history only for non-OK verdicts or explicit RecordHistory transitions.
		if eval.Verdict != core.VerdictOK || eval.RecordHistory {
			hopsJSON, err := marshalHops(eval.Hops)
			if err != nil {
				return core.SaveRunResult{}, fmt.Errorf("store: marshal hops: %w", err)
			}
			_, err = tx.ExecContext(ctx, `
INSERT INTO recon_evaluations (
	run_id, check_name, evaluated_at, tenant_id, environment_id, customer_id,
	entity_type, entity_id, verdict, failed_hop, expected_at, actual_at, lag_ms,
	expected_value, actual_value, drift_value, amount_at_risk, currency, hops_json
) VALUES (
	$1, $2, $3, $4, $5, $6,
	$7, $8, $9, $10, $11, $12, $13,
	$14, $15, $16, $17, $18, $19
);`,
				in.Run.RunID,
				eval.CheckName,
				now,
				eval.TenantID,
				eval.EnvironmentID,
				nullString(eval.CustomerID),
				eval.EntityType,
				eval.EntityID,
				string(eval.Verdict),
				nullString(eval.FailedHop),
				nullTime(eval.ExpectedAt),
				nullTime(eval.ActualAt),
				nullInt64(eval.LagMs),
				nullDecimal(eval.ExpectedValue),
				nullDecimal(eval.ActualValue),
				nullDecimal(eval.DriftValue),
				nullDecimal(eval.AmountAtRisk),
				nullString(eval.Currency),
				hopsJSON,
			)
			if err != nil {
				return core.SaveRunResult{}, fmt.Errorf("store: insert evaluation: %w", err)
			}
		}

		// 2. Upsert non-OK findings by fingerprint.
		if eval.Verdict != core.VerdictOK {
			chainJSON, err := marshalHops(eval.Hops)
			if err != nil {
				return core.SaveRunResult{}, fmt.Errorf("store: marshal chain_json: %w", err)
			}
			severity := eval.Severity
			if severity == "" {
				severity = core.SeverityWarning
			}
			findingID := "fnd_" + uuid.NewString()
			_, err = tx.ExecContext(ctx, `
INSERT INTO recon_findings (
	id, check_name, fingerprint, tenant_id, environment_id, customer_id,
	entity_type, entity_id, verdict, severity, failed_hop, lag_ms,
	expected_value, actual_value, drift_value, amount_at_risk, currency,
	chain_json, state, consecutive_hits, first_seen_at, last_seen_at
) VALUES (
	$1, $2, $3, $4, $5, $6,
	$7, $8, $9, $10, $11, $12,
	$13, $14, $15, $16, $17,
	$18, 'open', 1, $19, $19
)
ON CONFLICT (fingerprint) DO UPDATE SET
	verdict          = EXCLUDED.verdict,
	severity         = EXCLUDED.severity,
	failed_hop       = EXCLUDED.failed_hop,
	lag_ms           = EXCLUDED.lag_ms,
	expected_value   = EXCLUDED.expected_value,
	actual_value     = EXCLUDED.actual_value,
	drift_value      = EXCLUDED.drift_value,
	amount_at_risk   = EXCLUDED.amount_at_risk,
	currency         = EXCLUDED.currency,
	chain_json       = EXCLUDED.chain_json,
	last_seen_at     = EXCLUDED.last_seen_at,
	state            = CASE WHEN recon_findings.state = 'muted' THEN 'muted' ELSE 'open' END,
	consecutive_hits = CASE WHEN recon_findings.state = 'resolved' THEN 1 ELSE recon_findings.consecutive_hits + 1 END,
	first_seen_at    = CASE WHEN recon_findings.state = 'resolved' THEN EXCLUDED.first_seen_at ELSE recon_findings.first_seen_at END,
	resolved_at      = CASE WHEN recon_findings.state = 'resolved' THEN NULL ELSE recon_findings.resolved_at END,
	last_notified_at = CASE WHEN recon_findings.state = 'resolved' THEN NULL ELSE recon_findings.last_notified_at END,
	notify_count     = CASE WHEN recon_findings.state = 'resolved' THEN 0 ELSE recon_findings.notify_count END,
	recovery_notified_at = CASE WHEN recon_findings.state = 'resolved' THEN NULL ELSE recon_findings.recovery_notified_at END;`,
				findingID,
				eval.CheckName,
				eval.Fingerprint,
				eval.TenantID,
				eval.EnvironmentID,
				nullString(eval.CustomerID),
				eval.EntityType,
				eval.EntityID,
				string(eval.Verdict),
				string(severity),
				eval.FailedHop,
				nullInt64(eval.LagMs),
				nullDecimal(eval.ExpectedValue),
				nullDecimal(eval.ActualValue),
				nullDecimal(eval.DriftValue),
				nullDecimal(eval.AmountAtRisk),
				nullString(eval.Currency),
				chainJSON,
				now,
			)
			if err != nil {
				return core.SaveRunResult{}, fmt.Errorf("store: upsert finding %q: %w", eval.Fingerprint, err)
			}
		}
	}

	// 3. Resolve open findings that evaluated to OK.
	var resolvedFindings []core.Finding
	if len(resolvedFPs) > 0 {
		rows, err := tx.QueryContext(ctx, `
UPDATE recon_findings
SET state = 'resolved', resolved_at = $1
WHERE check_name = $2 AND state = 'open' AND fingerprint = ANY($3)
RETURNING id, check_name, fingerprint, tenant_id, environment_id, customer_id,
          entity_type, entity_id, verdict, severity, failed_hop, lag_ms,
          expected_value, actual_value, drift_value, amount_at_risk, currency,
          chain_json, state, consecutive_hits, first_seen_at, last_seen_at,
          resolved_at, last_notified_at, notify_count, recovery_notified_at;`,
			now, in.Run.CheckName, pq.Array(resolvedFPs),
		)
		if err != nil {
			return core.SaveRunResult{}, fmt.Errorf("store: resolve findings: %w", err)
		}
		for rows.Next() {
			f, err := scanFinding(rows)
			if err != nil {
				_ = rows.Close()
				return core.SaveRunResult{}, err
			}
			resolvedFindings = append(resolvedFindings, f)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return core.SaveRunResult{}, fmt.Errorf("store: iterate resolved findings: %w", err)
		}
		_ = rows.Close()
	}

	// 4. Insert recon_runs audit row.
	_, err = tx.ExecContext(ctx, `
INSERT INTO recon_runs (
	run_id, check_name, window_start, window_end,
	evaluated_count, ok_count, late_count, missed_count, drift_count,
	status, duration_ms, error, started_at, finished_at
) VALUES (
	$1, $2, $3, $4,
	$5, $6, $7, $8, $9,
	$10, $11, $12, $13, $14
);`,
		in.Run.RunID,
		in.Run.CheckName,
		in.Run.WindowStart.UTC(),
		in.Run.WindowEnd.UTC(),
		in.Run.EvaluatedCount,
		in.Run.OKCount,
		in.Run.LateCount,
		in.Run.MissedCount,
		in.Run.DriftCount,
		string(in.Run.Status),
		in.Run.DurationMs,
		nullString(in.Run.Error),
		in.Run.StartedAt.UTC(),
		in.Run.FinishedAt.UTC(),
	)
	if err != nil {
		return core.SaveRunResult{}, fmt.Errorf("store: insert run summary: %w", err)
	}

	// 5. Advance watermark on success when requested.
	if in.AdvanceWatermark && in.Run.Status == core.RunStatusOK {
		_, err = tx.ExecContext(ctx, `
INSERT INTO recon_watermarks (check_name, cursor_ts, last_run_id, updated_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (check_name) DO UPDATE SET
	cursor_ts   = EXCLUDED.cursor_ts,
	last_run_id = EXCLUDED.last_run_id,
	updated_at  = EXCLUDED.updated_at;`,
			in.Run.CheckName,
			in.NewWatermark.UTC(),
			in.Run.RunID,
			now,
		)
		if err != nil {
			return core.SaveRunResult{}, fmt.Errorf("store: advance watermark: %w", err)
		}
	}

	var openFindings []core.Finding
	if in.Run.Status == core.RunStatusOK {
		openFindings, err = queryOpenFindings(ctx, tx, in.Run.CheckName)
		if err != nil {
			return core.SaveRunResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return core.SaveRunResult{}, fmt.Errorf("store: commit save run tx: %w", err)
	}

	return core.SaveRunResult{
		OpenFindings:     openFindings,
		ResolvedFindings: resolvedFindings,
	}, nil
}

func (s *PostgresStore) MarkFindingsNotified(ctx context.Context, findingIDs []string, notifiedAt time.Time) error {
	if len(findingIDs) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE recon_findings
SET last_notified_at = $1,
    notify_count     = notify_count + 1
WHERE id = ANY($2);`,
		notifiedAt.UTC(), pq.Array(findingIDs),
	)
	if err != nil {
		return fmt.Errorf("store: mark findings notified: %w", err)
	}
	return nil
}

// ListPendingRecoveries returns resolved findings of checkName that were announced as
// open (notify_count > 0) but whose recovery notice has not been delivered yet, and that
// resolved at or after notBefore. Findings are returned as whole alert groups (tenant,
// environment, failed hop), oldest group first, so a recovery summary is never split
// across batches. Groups that still have an open finding are skipped before the limit is
// applied, so they cannot starve fully cleared groups. limit bounds the row count, except
// that a single group larger than limit is still returned whole.
func (s *PostgresStore) ListPendingRecoveries(ctx context.Context, checkName string, notBefore time.Time, limit int) ([]core.Finding, error) {
	if limit < 1 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
WITH eligible AS (
    SELECT f.*
    FROM recon_findings f
    WHERE f.check_name = $1
      AND f.state = 'resolved'
      AND f.notify_count > 0
      AND f.recovery_notified_at IS NULL
      AND f.resolved_at >= $2
      AND NOT EXISTS (
          SELECT 1 FROM recon_findings o
          WHERE o.check_name = f.check_name AND o.tenant_id = f.tenant_id
            AND o.environment_id = f.environment_id AND o.failed_hop = f.failed_hop
            AND o.state = 'open')
), grp AS (
    SELECT tenant_id, environment_id, failed_hop,
           MIN(resolved_at) AS oldest, COUNT(*) AS size
    FROM eligible
    GROUP BY tenant_id, environment_id, failed_hop
), budget AS (
    SELECT *, SUM(size) OVER (ORDER BY oldest, tenant_id, environment_id, failed_hop)::bigint AS running
    FROM grp
)
SELECT e.id, e.check_name, e.fingerprint, e.tenant_id, e.environment_id, e.customer_id,
       e.entity_type, e.entity_id, e.verdict, e.severity, e.failed_hop, e.lag_ms,
       e.expected_value, e.actual_value, e.drift_value, e.amount_at_risk, e.currency,
       e.chain_json, e.state, e.consecutive_hits, e.first_seen_at, e.last_seen_at,
       e.resolved_at, e.last_notified_at, e.notify_count, e.recovery_notified_at
FROM eligible e
JOIN budget b USING (tenant_id, environment_id, failed_hop)
WHERE b.running <= $3 OR b.running = b.size
ORDER BY b.oldest ASC, e.tenant_id, e.environment_id, e.failed_hop, e.resolved_at ASC, e.id ASC;`,
		checkName, notBefore.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list pending recoveries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []core.Finding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate pending recoveries: %w", err)
	}
	return out, nil
}

// MarkRecoveryNotified records that a recovery notice covering findings was delivered.
// A finding is marked only while it is still the resolution that was delivered (same
// resolved_at), so a late acknowledgement cannot retire a re-resolved finding whose own
// notice is still outstanding.
func (s *PostgresStore) MarkRecoveryNotified(ctx context.Context, findings []core.Finding, at time.Time) error {
	ids := make([]string, 0, len(findings))
	resolvedAts := make([]time.Time, 0, len(findings))
	for _, f := range findings {
		if f.ResolvedAt == nil {
			continue
		}
		ids = append(ids, f.ID)
		resolvedAts = append(resolvedAts, f.ResolvedAt.UTC())
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE recon_findings f
SET recovery_notified_at = $1
FROM unnest($2::text[], $3::timestamptz[]) AS v(id, resolved_at)
WHERE f.id = v.id AND f.state = 'resolved' AND f.resolved_at = v.resolved_at;`,
		at.UTC(), pq.Array(ids), pq.Array(resolvedAts),
	)
	if err != nil {
		return fmt.Errorf("store: mark recovery notified: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetLatestRuns(ctx context.Context) (map[string]core.RunSummary, error) {
	const q = `
SELECT DISTINCT ON (check_name)
       run_id, check_name, window_start, window_end,
       evaluated_count, ok_count, late_count, missed_count, drift_count,
       status, duration_ms, error, started_at, finished_at
FROM recon_runs
ORDER BY check_name, started_at DESC;`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: get latest runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]core.RunSummary)
	for rows.Next() {
		var r core.RunSummary
		var status string
		var errStr sql.NullString
		if err := rows.Scan(
			&r.RunID, &r.CheckName, &r.WindowStart, &r.WindowEnd,
			&r.EvaluatedCount, &r.OKCount, &r.LateCount, &r.MissedCount, &r.DriftCount,
			&status, &r.DurationMs, &errStr, &r.StartedAt, &r.FinishedAt,
		); err != nil {
			return nil, fmt.Errorf("store: scan latest run: %w", err)
		}
		r.Status = core.RunStatus(status)
		if errStr.Valid {
			r.Error = errStr.String
		}
		out[r.CheckName] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate latest runs: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) CountOpenFindingsByCheck(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT check_name, COUNT(*)
FROM recon_findings
WHERE state = 'open'
GROUP BY check_name;`)
	if err != nil {
		return nil, fmt.Errorf("store: count open findings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]int)
	for rows.Next() {
		var name string
		var count int
		if err := rows.Scan(&name, &count); err != nil {
			return nil, fmt.Errorf("store: scan open finding count: %w", err)
		}
		out[name] = count
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetDigestStats(ctx context.Context, since, until time.Time) (core.DigestStats, error) {
	since, until = since.UTC(), until.UTC()
	stats := core.DigestStats{
		WindowStart: since,
		WindowEnd:   until,
	}

	// 1. Per-check run counts and evaluation totals.
	byCheckMap := make(map[string]*core.DigestCheckStats)
	rows, err := s.db.QueryContext(ctx, `
SELECT check_name,
       COUNT(*) AS runs,
       COUNT(*) FILTER (WHERE status = 'error') AS failed_runs,
       COALESCE(SUM(evaluated_count), 0) AS evals
FROM recon_runs
WHERE started_at >= $1 AND started_at < $2
GROUP BY check_name;`, since, until)
	if err != nil {
		return stats, fmt.Errorf("store: digest runs: %w", err)
	}
	for rows.Next() {
		var cs core.DigestCheckStats
		if err := rows.Scan(&cs.CheckName, &cs.Runs, &cs.FailedRuns, &cs.Evaluations); err != nil {
			_ = rows.Close()
			return stats, fmt.Errorf("store: scan digest run: %w", err)
		}
		stats.TotalRuns += cs.Runs
		stats.FailedRuns += cs.FailedRuns
		stats.TotalEvaluations += cs.Evaluations
		cp := cs
		byCheckMap[cs.CheckName] = &cp
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return stats, err
	}

	// 2. Open findings & resolved in window.
	openCounts, err := s.CountOpenFindingsByCheck(ctx)
	if err != nil {
		return stats, err
	}
	for name, cnt := range openCounts {
		stats.OpenFindings += cnt
		cs, ok := byCheckMap[name]
		if !ok {
			cs = &core.DigestCheckStats{CheckName: name}
			byCheckMap[name] = cs
		}
		cs.OpenFindings = cnt
	}

	resRows, err := s.db.QueryContext(ctx, `
SELECT check_name, COUNT(*)
FROM recon_findings
WHERE state = 'resolved' AND resolved_at >= $1 AND resolved_at < $2
GROUP BY check_name;`, since, until)
	if err != nil {
		return stats, fmt.Errorf("store: digest resolved findings: %w", err)
	}
	for resRows.Next() {
		var name string
		var cnt int
		if err := resRows.Scan(&name, &cnt); err != nil {
			_ = resRows.Close()
			return stats, err
		}
		stats.ResolvedInWindow += cnt
		cs, ok := byCheckMap[name]
		if !ok {
			cs = &core.DigestCheckStats{CheckName: name}
			byCheckMap[name] = cs
		}
		cs.ResolvedInWindow = cnt
	}
	_ = resRows.Close()
	if err := resRows.Err(); err != nil {
		return stats, err
	}

	// 3. p50/p95 lag from recon_evaluations.
	var p50, p95 sql.NullFloat64
	if err := s.db.QueryRowContext(ctx, `
SELECT PERCENTILE_CONT(0.50) WITHIN GROUP (ORDER BY lag_ms),
       PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY lag_ms)
FROM recon_evaluations
WHERE evaluated_at >= $1 AND evaluated_at < $2 AND lag_ms IS NOT NULL;`,
		since, until,
	).Scan(&p50, &p95); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return stats, fmt.Errorf("store: digest lag percentiles: %w", err)
	}
	if p50.Valid {
		v := int64(math.Round(p50.Float64))
		stats.P50LagMs = &v
	}
	if p95.Valid {
		v := int64(math.Round(p95.Float64))
		stats.P95LagMs = &v
	}

	// 4. Worst drift (largest ABS(drift_value)) in window.
	var driftStr, curr sql.NullString
	err = s.db.QueryRowContext(ctx, `
SELECT drift_value::text, currency
FROM recon_evaluations
WHERE evaluated_at >= $1 AND evaluated_at < $2 AND drift_value IS NOT NULL
ORDER BY ABS(drift_value) DESC
LIMIT 1;`, since, until).Scan(&driftStr, &curr)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return stats, fmt.Errorf("store: digest worst drift: %w", err)
	}
	if driftStr.Valid {
		if d, parseErr := decimal.NewFromString(driftStr.String); parseErr == nil {
			stats.WorstDrift = &d
			stats.WorstDriftCurrency = curr.String
		}
	}

	names := make([]string, 0, len(byCheckMap))
	for k := range byCheckMap {
		names = append(names, k)
	}
	sort.Strings(names)
	stats.ByCheck = make([]core.DigestCheckStats, 0, len(names))
	for _, k := range names {
		stats.ByCheck = append(stats.ByCheck, *byCheckMap[k])
	}

	return stats, nil
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// EnsureMonthlyPartitions creates missing monthly partitions for recon_evaluations
// from now's UTC month through monthsAhead future months.
func (s *PostgresStore) EnsureMonthlyPartitions(ctx context.Context, now time.Time, monthsAhead int) error {
	return ensureMonthlyPartitions(ctx, s.db, now, monthsAhead)
}

func ensureMonthlyPartitions(ctx context.Context, exec sqlExecer, now time.Time, monthsAhead int) error {
	specs := PartitionsToCreate(now, monthsAhead)
	for _, spec := range specs {
		if !IsValidPartitionName(spec.Name) {
			return fmt.Errorf("store: invalid partition name %q", spec.Name)
		}
		// spec.Name is strictly validated by IsValidPartitionName (^recon_evaluations_YYYY_MM$)
		// and bounds are UTC first-of-month RFC3339 timestamps computed internally.
		ddl := fmt.Sprintf( // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF recon_evaluations FOR VALUES FROM ('%s') TO ('%s');`,
			pq.QuoteIdentifier(spec.Name),
			spec.Start.Format(time.RFC3339),
			spec.End.Format(time.RFC3339),
		)
		if _, err := exec.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("store: create partition %q: %w", spec.Name, err)
		}
	}
	return nil
}

// DropOldPartitions drops expired monthly partitions of recon_evaluations via DROP TABLE.
func (s *PostgresStore) DropOldPartitions(ctx context.Context, now time.Time, retentionMonths int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT c.relname
FROM pg_inherits i
JOIN pg_class p ON p.oid = i.inhparent
JOIN pg_class c ON c.oid = i.inhrelid
WHERE p.relname = 'recon_evaluations'
  AND p.relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema());`)
	if err != nil {
		return nil, fmt.Errorf("store: list evaluation partitions: %w", err)
	}
	var existing []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: scan partition name: %w", err)
		}
		existing = append(existing, name)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	toDrop := PartitionsToDrop(existing, now, retentionMonths)
	dropped := make([]string, 0, len(toDrop))
	for _, name := range toDrop {
		if !IsValidPartitionName(name) {
			continue
		}
		// name is strictly validated by IsValidPartitionName (^recon_evaluations_YYYY_MM$).
		dropSQL := fmt.Sprintf(`DROP TABLE IF EXISTS %s;`, pq.QuoteIdentifier(name)) // nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query
		if _, err := s.db.ExecContext(ctx, dropSQL); err != nil {
			return dropped, fmt.Errorf("store: drop partition %q: %w", name, err)
		}
		dropped = append(dropped, name)
	}
	return dropped, nil
}

// PruneResolvedFindings deletes resolved findings older than olderThan in bounded batches.
func (s *PostgresStore) PruneResolvedFindings(ctx context.Context, olderThan time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}
	res, err := s.db.ExecContext(ctx, `
DELETE FROM recon_findings
WHERE state = 'resolved' AND resolved_at < $1
  AND id IN (
	SELECT id FROM recon_findings
	WHERE state = 'resolved' AND resolved_at < $1
	LIMIT $2
);`, olderThan.UTC(), batchSize)
	if err != nil {
		return 0, fmt.Errorf("store: prune resolved findings: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: prune rows affected: %w", err)
	}
	return n, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanFinding(sc rowScanner) (core.Finding, error) {
	var f core.Finding
	var customerID, currency sql.NullString
	var verdict, severity, state string
	var lagMs sql.NullInt64
	var expVal, actVal, driftVal, riskVal sql.NullString
	var chainRaw []byte
	var resolvedAt, lastNotifiedAt, recoveryNotifiedAt sql.NullTime

	err := sc.Scan(
		&f.ID, &f.CheckName, &f.Fingerprint, &f.TenantID, &f.EnvironmentID, &customerID,
		&f.EntityType, &f.EntityID, &verdict, &severity, &f.FailedHop, &lagMs,
		&expVal, &actVal, &driftVal, &riskVal, &currency,
		&chainRaw, &state, &f.ConsecutiveHits, &f.FirstSeenAt, &f.LastSeenAt,
		&resolvedAt, &lastNotifiedAt, &f.NotifyCount, &recoveryNotifiedAt,
	)
	if err != nil {
		return core.Finding{}, fmt.Errorf("store: scan finding: %w", err)
	}
	f.CustomerID = customerID.String
	f.Currency = currency.String
	f.Verdict = core.Verdict(verdict)
	f.Severity = core.Severity(severity)
	f.State = core.FindingState(state)
	f.FirstSeenAt = f.FirstSeenAt.UTC()
	f.LastSeenAt = f.LastSeenAt.UTC()
	if lagMs.Valid {
		v := lagMs.Int64
		f.LagMs = &v
	}
	if expVal.Valid {
		if d, err := decimal.NewFromString(expVal.String); err == nil {
			f.ExpectedValue = &d
		}
	}
	if actVal.Valid {
		if d, err := decimal.NewFromString(actVal.String); err == nil {
			f.ActualValue = &d
		}
	}
	if driftVal.Valid {
		if d, err := decimal.NewFromString(driftVal.String); err == nil {
			f.DriftValue = &d
		}
	}
	if riskVal.Valid {
		if d, err := decimal.NewFromString(riskVal.String); err == nil {
			f.AmountAtRisk = &d
		}
	}
	if resolvedAt.Valid {
		t := resolvedAt.Time.UTC()
		f.ResolvedAt = &t
	}
	if lastNotifiedAt.Valid {
		t := lastNotifiedAt.Time.UTC()
		f.LastNotifiedAt = &t
	}
	if recoveryNotifiedAt.Valid {
		t := recoveryNotifiedAt.Time.UTC()
		f.RecoveryNotifiedAt = &t
	}
	if len(chainRaw) > 0 {
		if err := json.Unmarshal(chainRaw, &f.Hops); err != nil {
			return core.Finding{}, fmt.Errorf("store: unmarshal chain_json: %w", err)
		}
	}
	return f, nil
}

func marshalHops(hops []core.Hop) ([]byte, error) {
	if hops == nil {
		hops = []core.Hop{}
	}
	return json.Marshal(hops)
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}

func nullInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func nullDecimal(d *decimal.Decimal) sql.NullString {
	if d == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: d.String(), Valid: true}
}
