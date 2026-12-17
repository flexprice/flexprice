package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
)

// StoreProbe is the narrow store contract required by the HTTP health and status server.
type StoreProbe interface {
	Ping(ctx context.Context) error
	GetLatestRuns(ctx context.Context) (map[string]core.RunSummary, error)
}

// HealthProvider is the narrow runner contract required by the HTTP server.
type HealthProvider interface {
	Health(ctx context.Context) ([]core.CheckHealth, bool)
	StartedAt() time.Time
	Uptime() time.Duration
}

// HealthResponse is the JSON payload returned by GET /healthz.
type HealthResponse struct {
	Status     string             `json:"status"`
	StoreOK    bool               `json:"store_ok"`
	StoreError string             `json:"store_error,omitempty"`
	Checks     []core.CheckHealth `json:"checks"`
}

// CheckStatusEntry combines live runner health with the latest persisted run summary.
type CheckStatusEntry struct {
	core.CheckHealth
	LatestRun *core.RunSummary `json:"latest_run,omitempty"`
}

// StatusResponse is the JSON payload returned by GET /status.
type StatusResponse struct {
	StartedAt     time.Time          `json:"started_at"`
	UptimeSeconds int64              `json:"uptime_seconds"`
	Uptime        string             `json:"uptime"`
	Checks        []CheckStatusEntry `json:"checks"`
}

// Server exposes /healthz (dead-man's switch) and /status endpoints.
type Server struct {
	addr   string
	store  StoreProbe
	runner HealthProvider
	log    *slog.Logger
	mux    *http.ServeMux
}

// New constructs a Server bound to addr (e.g. ":8095").
func New(addr string, st StoreProbe, runner HealthProvider, lg *slog.Logger) *Server {
	if lg == nil {
		lg = slog.Default()
	}
	s := &Server{
		addr:   addr,
		store:  st,
		runner: runner,
		log:    lg,
		mux:    http.NewServeMux(),
	}
	// TODO(security): /healthz and /status are unauthenticated by design. reconprobe must
	// only be reachable on the internal network (ClusterIP service, no public ingress).
	// Revisit with a bearer token or an internal-only listener if that assumption changes.
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /status", s.handleStatus)
	return s
}

// Handler returns the underlying http.Handler (useful for httptest).
func (s *Server) Handler() http.Handler {
	return s.mux
}

// ListenAndServe starts the HTTP server and gracefully shuts down when ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	httpSrv := &http.Server{
		Addr:              s.addr,
		Handler:           s.mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		s.log.Info("http server listening", "addr", s.addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			return err
		}
		return <-errCh
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	resp := HealthResponse{
		Status:  "ok",
		StoreOK: true,
		Checks:  []core.CheckHealth{},
	}

	if s.store != nil {
		if err := s.store.Ping(ctx); err != nil {
			s.log.ErrorContext(ctx, "healthz store ping failed", "error", err)
			resp.StoreOK = false
			resp.StoreError = "store_unavailable"
		}
	}

	checksHealthy := true
	if s.runner != nil {
		checks, ok := s.runner.Health(ctx)
		resp.Checks = sanitizeCheckHealth(checks)
		checksHealthy = ok
	}

	statusCode := http.StatusOK
	if !resp.StoreOK || !checksHealthy {
		resp.Status = "unhealthy"
		statusCode = http.StatusServiceUnavailable
	}

	writeJSON(w, statusCode, resp)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	var latestRuns map[string]core.RunSummary
	if s.store != nil {
		runs, err := s.store.GetLatestRuns(ctx)
		if err != nil {
			s.log.ErrorContext(ctx, "status latest runs query failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
			return
		}
		latestRuns = runs
	}

	var startedAt time.Time
	var uptime time.Duration
	var checks []core.CheckHealth
	if s.runner != nil {
		startedAt = s.runner.StartedAt()
		uptime = s.runner.Uptime()
		checks, _ = s.runner.Health(ctx)
	}

	entries := make([]CheckStatusEntry, 0, len(checks))
	for _, ch := range sanitizeCheckHealth(checks) {
		entry := CheckStatusEntry{CheckHealth: ch}
		if latestRuns != nil {
			if lr, ok := latestRuns[ch.CheckName]; ok {
				cp := lr
				if cp.Error != "" {
					cp.Error = "check_failed"
				}
				entry.LatestRun = &cp
			}
		}
		entries = append(entries, entry)
	}

	writeJSON(w, http.StatusOK, StatusResponse{
		StartedAt:     startedAt,
		UptimeSeconds: int64(uptime.Seconds()),
		Uptime:        uptime.Round(time.Second).String(),
		Checks:        entries,
	})
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}

// sanitizeCheckHealth redacts raw internal error strings before returning check health
// over unauthenticated cluster probe endpoints.
func sanitizeCheckHealth(in []core.CheckHealth) []core.CheckHealth {
	if len(in) == 0 {
		return in
	}
	out := make([]core.CheckHealth, len(in))
	for i, ch := range in {
		if ch.LastError != "" {
			ch.LastError = "check_failed"
		}
		out[i] = ch
	}
	return out
}
