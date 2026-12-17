package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ErrLeaseLost is returned by SaveRunAndResults when the runner no longer holds
// an active lease for the check at commit time.
var ErrLeaseLost = errors.New("store: check lease lost or expired")

// ReconStore is the full persistence contract for the dedicated reconprobe database.
//
// Scope: this database belongs to reconprobe alone (runs, findings, digests, retention),
// so its fleet-wide reads and maintenance writes (ListOpenFindings, MarkFindingsNotified,
// CountOpenFindingsByCheck, GetDigestStats, PruneResolvedFindings) operate on reconprobe's
// own rows, not on tenant data. This is the documented exception in the repository
// AGENTS.md (Hard invariants > Multi-tenancy). Discovery over Flexprice stores stays
// read-only and tenant-scoped in the sources package.
type ReconStore interface {
	Migrate(ctx context.Context) error
	Ping(ctx context.Context) error
	Close() error
	AcquireLease(ctx context.Context, checkName, holderID string, ttl time.Duration, now time.Time) (bool, error)
	ReleaseLease(ctx context.Context, checkName, holderID string) error
	GetWatermark(ctx context.Context, checkName string) (time.Time, bool, error)
	ListOpenFindings(ctx context.Context, checkName string) ([]core.Finding, error)
	SaveRunAndResults(ctx context.Context, in core.SaveRunInput) (core.SaveRunResult, error)
	MarkFindingsNotified(ctx context.Context, findingIDs []string, notifiedAt time.Time) error
	ListPendingRecoveries(ctx context.Context, checkName string, notBefore time.Time, limit int) ([]core.Finding, error)
	MarkRecoveryNotified(ctx context.Context, findingIDs []string, at time.Time) error
	GetLatestRuns(ctx context.Context) (map[string]core.RunSummary, error)
	CountOpenFindingsByCheck(ctx context.Context) (map[string]int, error)
	GetDigestStats(ctx context.Context, since, until time.Time) (core.DigestStats, error)
	EnsureMonthlyPartitions(ctx context.Context, now time.Time, monthsAhead int) error
	DropOldPartitions(ctx context.Context, now time.Time, retentionMonths int) ([]string, error)
	PruneResolvedFindings(ctx context.Context, olderThan time.Time, batchSize int) (int64, error)
}

// MigrationFile represents one embedded SQL migration ordered by filename.
type MigrationFile struct {
	Version string
	SQL     string
}

// EmbeddedMigrations returns all embedded SQL migrations sorted lexicographically by version.
func EmbeddedMigrations() ([]MigrationFile, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("store: read embedded migrations: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	out := make([]MigrationFile, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(migrationsFS, "migrations/"+name)
		if err != nil {
			return nil, fmt.Errorf("store: read migration %q: %w", name, err)
		}
		out = append(out, MigrationFile{
			Version: name,
			SQL:     string(raw),
		})
	}
	return out, nil
}

// PartitionSpec describes a single monthly partition of recon_evaluations.
type PartitionSpec struct {
	Name  string
	Start time.Time // Inclusive UTC start (YYYY-MM-01T00:00:00Z)
	End   time.Time // Exclusive UTC end (next month's 1st at 00:00:00Z)
}

var validPartitionNameRe = regexp.MustCompile(`^recon_evaluations_(\d{4})_(0[1-9]|1[0-2])$`)

// PartitionName returns the canonical monthly partition name: recon_evaluations_YYYY_MM.
func PartitionName(year int, month time.Month) string {
	return fmt.Sprintf("recon_evaluations_%04d_%02d", year, int(month))
}

// IsValidPartitionName validates that name strictly matches recon_evaluations_YYYY_MM.
// Always validate before interpolating partition names into DDL statements.
func IsValidPartitionName(name string) bool {
	return validPartitionNameRe.MatchString(name)
}

// ParsePartitionMonth extracts the UTC start-of-month timestamp from a valid partition name.
func ParsePartitionMonth(name string) (time.Time, bool) {
	m := validPartitionNameRe.FindStringSubmatch(name)
	if len(m) != 3 {
		return time.Time{}, false
	}
	year, err := strconv.Atoi(m[1])
	if err != nil {
		return time.Time{}, false
	}
	month, err := strconv.Atoi(m[2])
	if err != nil {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC), true
}

// MonthlyPartitionBounds returns [start, end) UTC bounds for the given year and month.
func MonthlyPartitionBounds(year int, month time.Month) (time.Time, time.Time) {
	start := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	return start, end
}

// PartitionsToCreate returns PartitionSpecs covering the current UTC month and monthsAhead future months.
func PartitionsToCreate(now time.Time, monthsAhead int) []PartitionSpec {
	if monthsAhead < 0 {
		monthsAhead = 0
	}
	now = now.UTC()
	base := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	specs := make([]PartitionSpec, 0, monthsAhead+1)
	for i := 0; i <= monthsAhead; i++ {
		m := base.AddDate(0, i, 0)
		start, end := MonthlyPartitionBounds(m.Year(), m.Month())
		specs = append(specs, PartitionSpec{
			Name:  PartitionName(m.Year(), m.Month()),
			Start: start,
			End:   end,
		})
	}
	return specs
}

// PartitionsToDrop filters existing partition names and returns those whose entire
// time range is strictly older than retentionMonths before now (i.e. partition end <= now - retentionMonths).
// This guarantees no evaluation newer than retentionMonths is ever prematurely dropped.
func PartitionsToDrop(existing []string, now time.Time, retentionMonths int) []string {
	if retentionMonths < 1 {
		return nil
	}
	nowUTC := now.UTC()
	// Anchor on the first of the current UTC month to avoid Go AddDate month-end
	// overflow (e.g. May 31 - 3 months normalizing Feb 31 -> Mar 3 and dropping Feb early).
	cutoff := time.Date(nowUTC.Year(), nowUTC.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -retentionMonths, 0)
	var drop []string
	for _, name := range existing {
		start, ok := ParsePartitionMonth(name)
		if !ok {
			continue
		}
		end := start.AddDate(0, 1, 0)
		if !end.After(cutoff) {
			drop = append(drop, name)
		}
	}
	sort.Strings(drop)
	return drop
}
