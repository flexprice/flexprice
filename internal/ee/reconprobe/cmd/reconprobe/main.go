package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/httpserver"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/incident"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/store"
)

func main() {
	lg := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(lg)

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(ctx, os.Args[2:], lg)
	case "once":
		err = cmdOnce(ctx, os.Args[2:], lg)
	case "validate":
		err = cmdValidate(ctx, os.Args[2:], lg)
	case "migrate":
		err = cmdMigrate(ctx, os.Args[2:], lg)
	case "status":
		err = cmdStatus(ctx, os.Args[2:], lg)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", os.Args[1])
		printUsage()
		os.Exit(2)
	}

	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		lg.Error("command failed", "subcommand", os.Args[1], "error", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprint(os.Stderr, `Usage: reconprobe <subcommand> [flags]

Subcommands:
  run       Run migrations, HTTP server (/healthz, /status), and scheduled checks
  once      Run a single check once (supports --check, --from, --to, --dry-run)
  validate  Validate YAML configuration and optional database connectivity
  migrate   Apply embedded SQL migrations and ensure monthly evaluation partitions
  status    Query latest run summaries and open finding counts from the reconprobe DB
`)
}

func cmdRun(ctx context.Context, args []string, lg *slog.Logger) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to reconprobe YAML config file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Store.DSN) == "" {
		return errors.New("store.dsn is required for 'reconprobe run'")
	}

	st, err := store.OpenPostgres(cfg.Store.DSN, cfg.Store.MaxOpenConns)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if err := st.Ping(ctx); err != nil {
		return fmt.Errorf("ping reconprobe store: %w", err)
	}
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate reconprobe store: %w", err)
	}

	src := buildSources(cfg)
	defer func() { _ = src.Close() }()

	reg := buildRegistry(cfg)
	notifier := buildNotifier(cfg, lg)
	tracker := incident.NewTracker(notifier, st, incident.TrackerConfig{
		RenotifyEvery:       cfg.Slack.RenotifyEvery,
		InfraErrorThreshold: cfg.Slack.InfraErrorThreshold,
		Logger:              lg,
	})

	runner := core.NewRunner(reg, src, st, tracker, core.RunnerConfig{
		RetentionEvaluationsMonths:    cfg.Store.Retention.EvaluationsMonths,
		RetentionResolvedFindingsDays: cfg.Store.Retention.ResolvedFindingsDays,
		DailyDigestUTCHour:            cfg.Slack.DailyDigestUTCHour,
		Logger:                        lg,
	})

	httpAddr := fmt.Sprintf(":%d", cfg.HTTP.Port)
	httpSrv := httpserver.New(httpAddr, st, runner, lg)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)
	go func() {
		errCh <- httpSrv.ListenAndServe(runCtx)
	}()
	go func() {
		errCh <- runner.Start(runCtx)
	}()

	firstErr := <-errCh
	cancel()
	secondErr := <-errCh
	if firstErr != nil {
		return firstErr
	}
	return secondErr
}

func cmdOnce(ctx context.Context, args []string, lg *slog.Logger) error {
	fs := flag.NewFlagSet("once", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to reconprobe YAML config file")
	checkName := fs.String("check", "", "Name of the check to execute")
	fromStr := fs.String("from", "", "Explicit window start (RFC3339)")
	toStr := fs.String("to", "", "Explicit window end (RFC3339)")
	dryRun := fs.Bool("dry-run", false, "Run without persisting to Postgres or posting to Slack")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(*checkName) == "" {
		return errors.New("--check is required")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	opts := core.RunOnceOptions{DryRun: *dryRun}
	if *fromStr != "" {
		t, err := time.Parse(time.RFC3339, *fromStr)
		if err != nil {
			return fmt.Errorf("parse --from %q: %w", *fromStr, err)
		}
		opts.From = &t
	}
	if *toStr != "" {
		t, err := time.Parse(time.RFC3339, *toStr)
		if err != nil {
			return fmt.Errorf("parse --to %q: %w", *toStr, err)
		}
		opts.To = &t
	}

	var st store.ReconStore
	if *dryRun && strings.TrimSpace(cfg.Store.DSN) == "" {
		st = store.NewMemoryStore()
	} else {
		if strings.TrimSpace(cfg.Store.DSN) == "" {
			return errors.New("store.dsn is required (or pass --dry-run)")
		}
		pg, err := store.OpenPostgres(cfg.Store.DSN, cfg.Store.MaxOpenConns)
		if err != nil {
			return err
		}
		defer func() { _ = pg.Close() }()
		st = pg
	}

	src := buildSources(cfg)
	defer func() { _ = src.Close() }()

	reg := buildRegistry(cfg)
	var tracker core.IncidentHandler
	if !*dryRun {
		tracker = incident.NewTracker(buildNotifier(cfg, lg), st, incident.TrackerConfig{
			RenotifyEvery:       cfg.Slack.RenotifyEvery,
			InfraErrorThreshold: cfg.Slack.InfraErrorThreshold,
			Logger:              lg,
		})
	}

	runner := core.NewRunner(reg, src, st, tracker, core.RunnerConfig{Logger: lg})
	summary, evals, err := runner.RunOnce(ctx, *checkName, opts)
	if err != nil {
		if names := reg.Names(); len(names) == 0 {
			return fmt.Errorf("%w (no checks registered yet)", err)
		} else {
			return fmt.Errorf("%w (registered checks: %s)", err, strings.Join(names, ", "))
		}
	}

	if summary.Status == core.RunStatusSkipped {
		return fmt.Errorf("check %q did not run: lease held by another runner", *checkName)
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{
		"summary":     summary,
		"evaluations": evals,
		"dry_run":     *dryRun,
	})
}

func cmdValidate(ctx context.Context, args []string, lg *slog.Logger) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to reconprobe YAML config file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if strings.TrimSpace(cfg.Store.DSN) != "" {
		st, err := store.OpenPostgres(cfg.Store.DSN, 2)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := st.Ping(pingCtx); err != nil {
			return fmt.Errorf("validate store connectivity: %w", err)
		}
		lg.Info("store connectivity verified")
	}

	fmt.Println("config valid")
	return nil
}

func cmdMigrate(ctx context.Context, args []string, lg *slog.Logger) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to reconprobe YAML config file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Store.DSN) == "" {
		return errors.New("store.dsn is required for 'reconprobe migrate'")
	}

	st, err := store.OpenPostgres(cfg.Store.DSN, cfg.Store.MaxOpenConns)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if err := st.Migrate(ctx); err != nil {
		return err
	}
	lg.Info("migrations and monthly partitions applied successfully")
	return nil
}

func cmdStatus(ctx context.Context, args []string, _ *slog.Logger) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to reconprobe YAML config file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Store.DSN) == "" {
		return errors.New("store.dsn is required for 'reconprobe status'")
	}

	st, err := store.OpenPostgres(cfg.Store.DSN, 2)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	runs, err := st.GetLatestRuns(ctx)
	if err != nil {
		return err
	}
	openCounts, err := st.CountOpenFindingsByCheck(ctx)
	if err != nil {
		return err
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{
		"latest_runs":   runs,
		"open_findings": openCounts,
	})
}

func buildSources(cfg *config.Config) sources.Sources {
	return sources.NewNopSources(sources.Scope{
		TenantAllowlist:   cfg.Scope.TenantAllowlist,
		TenantExcludelist: cfg.Scope.TenantExcludelist,
	})
}

func buildRegistry(_ *config.Config) *core.Registry {
	// Concrete checks (starting with checks/wallet_alerts in PR 2) register here.
	return core.NewRegistry()
}

func buildNotifier(cfg *config.Config, lg *slog.Logger) incident.Notifier {
	if cfg.Slack.WebhookURL == "" && cfg.Slack.BotToken == "" {
		lg.Warn("neither slack.webhook_url nor slack.bot_token configured; alerts disabled")
		return incident.NopNotifier{}
	}
	return incident.NewSlackNotifier(cfg.Slack.WebhookURL, cfg.Slack.BotToken, cfg.Slack.Channel, nil, lg)
}
