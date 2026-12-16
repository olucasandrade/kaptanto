// Package admin implements Kaptanto's live control-plane HTTP API: tape
// inspection, point-in-time rewind, replay jobs, hash-chain verification, and
// the universal event tap used by `kaptanto listen`.
package admin

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/olucasandrade/kaptanto/internal/actionstate"
	"github.com/olucasandrade/kaptanto/internal/auth"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/dlq"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/output/sse"
	"github.com/olucasandrade/kaptanto/internal/router"
)

// Options configures the live admin server.
type Options struct {
	Addr           string
	AuthToken      string
	TLS            *tls.Config
	Insecure       bool
	AllowRemote    bool
	MaxReplayJobs  int
	Version        string
	Output         string
	SourceType     string
	DataDir        string
	Retention      time.Duration
	EventLog       eventlog.EventLog
	NumPartitions  uint32
	Router         *router.Router
	Metrics        *observability.KaptantoMetrics
	HealthHandler  http.Handler
	Config         *config.Config
	DLQ            dlq.Store
	ActionStore    actionstate.Store
	CheckpointFile string
	PublicKeyFile  string
	Logger         *slog.Logger
	Listener       net.Listener
}

// Server is the live admin HTTP server.
type Server struct {
	opts Options
	log  *slog.Logger

	mux    *http.ServeMux
	http   *http.Server
	ln     net.Listener
	sse    *sse.SSEServer
	replay *replayManager

	ctxMu   sync.Mutex
	rootCtx context.Context

	mu        sync.Mutex
	closed    bool
	startedAt time.Time
}

// New constructs the admin server and registers all handlers.
func New(opts Options) (*Server, error) {
	if opts.EventLog == nil {
		return nil, fmt.Errorf("admin: EventLog is required")
	}
	if opts.NumPartitions == 0 {
		opts.NumPartitions = 64
	}
	if opts.MaxReplayJobs <= 0 {
		opts.MaxReplayJobs = 1
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	s := &Server{opts: opts, log: log, mux: http.NewServeMux(), startedAt: time.Now().UTC()}
	if opts.Router != nil {
		s.sse = sse.NewSSEServer(opts.Router, opts.Metrics, "", 15*time.Second, nil, nil, "")
	}
	s.replay = newReplayManager(opts.Config, opts.Metrics, opts.MaxReplayJobs, opts.NumPartitions, opts.EventLog, log)

	// Static dashboard shell is intentionally unauthenticated (contains no
	// data); every API call it makes still requires the admin bearer token.
	s.mux.HandleFunc("/dashboard", s.handleDashboard)
	s.mux.HandleFunc("/dashboard/", s.handleDashboard)
	s.mux.HandleFunc("/", s.handleRoot)
	s.mux.HandleFunc("/admin/v1/status", s.handleStatus)
	s.mux.HandleFunc("/admin/v1/metrics", s.handleMetrics)
	s.mux.HandleFunc("/admin/v1/health", s.handleHealth)
	s.mux.HandleFunc("/admin/v1/actions", s.handleActions)
	s.mux.HandleFunc("/admin/v1/doctor", s.handleDoctor)
	s.mux.HandleFunc("/admin/v1/rewind/apply", s.handleRewindApply)
	s.mux.HandleFunc("/admin/v1/tape", s.handleTape)
	s.mux.HandleFunc("/admin/v1/rewind", s.handleRewind)
	s.mux.HandleFunc("/admin/v1/replay", s.handleReplaySubmit)
	s.mux.HandleFunc("/admin/v1/replays", s.handleReplayList)
	s.mux.HandleFunc("/admin/v1/replays/", s.handleReplayItem)
	s.mux.HandleFunc("/admin/v1/verify", s.handleVerify)
	s.mux.HandleFunc("/admin/v1/stream", s.handleStream)
	if opts.DLQ != nil {
		s.mux.HandleFunc("/admin/v1/dlq", s.handleDLQList)
		s.mux.HandleFunc("/admin/v1/dlq/", s.handleDLQItem)
	}
	return s, nil
}

// Handler returns the authenticated admin HTTP handler. Static dashboard
// assets are public UI shell only; all /admin/v1/* endpoints require auth.
func (s *Server) Handler() http.Handler {
	if s.opts.AuthToken == "" {
		return s.mux
	}
	protected := auth.Middleware(s.opts.AuthToken, s.mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dashboard" || strings.HasPrefix(r.URL.Path, "/dashboard/") || r.URL.Path == "/" {
			s.mux.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

// SetRootContext lets tests or pipeline wiring bind jobs to a lifetime.
func (s *Server) SetRootContext(ctx context.Context) {
	s.ctxMu.Lock()
	s.rootCtx = ctx
	s.ctxMu.Unlock()
}

func (s *Server) baseContext() context.Context {
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	if s.rootCtx != nil {
		return s.rootCtx
	}
	return context.Background()
}

// Run starts serving until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	s.SetRootContext(ctx)
	ln := s.opts.Listener
	if ln == nil {
		if s.opts.Addr == "" {
			return fmt.Errorf("admin: empty address")
		}
		var err error
		ln, err = net.Listen("tcp", s.opts.Addr)
		if err != nil {
			return fmt.Errorf("admin: listen %s: %w", s.opts.Addr, err)
		}
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		TLSConfig:         s.opts.TLS,
	}
	s.http = srv
	s.log.Info("admin: listening", "addr", ln.Addr().String(), "tls", s.opts.TLS != nil)

	errCh := make(chan error, 1)
	go func() {
		var err error
		if s.opts.TLS != nil {
			err = srv.ServeTLS(ln, "", "")
		} else {
			err = srv.Serve(ln)
		}
		if err == http.ErrServerClosed {
			err = nil
		}
		errCh <- err
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		s.replay.Close()
		<-errCh
		return nil
	case err := <-errCh:
		s.replay.Close()
		return err
	}
}

// Close stops the listener and cancels replay jobs.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	srv := s.http
	s.mu.Unlock()
	s.replay.Close()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return srv.Shutdown(ctx)
	}
	return nil
}

// Addr returns the listener address once Run has started.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return nil
	}
	return s.ln.Addr()
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	type chain interface {
		ChainTips(ctx context.Context) ([]eventlog.ChainTip, error)
	}
	now := time.Now().UTC()
	status := map[string]any{
		"ok":              true,
		"version":         s.opts.Version,
		"output":          s.opts.Output,
		"source_type":     s.opts.SourceType,
		"data_dir":        s.opts.DataDir,
		"retention":       s.opts.Retention.String(),
		"active_replays":  s.replay.ActiveCount(),
		"replay_jobs":     s.replay.TotalCount(),
		"hash_chain":      false,
		"checkpoint_file": s.opts.CheckpointFile,
		"server_time":     now.Format(time.RFC3339),
		"started_at":      s.startedAt.Format(time.RFC3339),
		"uptime_seconds":  int64(now.Sub(s.startedAt).Seconds()),
		"config":          map[string]any{},
	}
	if s.opts.Config != nil {
		var tables []string
		for t := range s.opts.Config.Tables {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		status["config"] = map[string]any{
			"tables":        tables,
			"all_tables":    s.opts.Config.AllowAllTables,
			"actions_count": len(s.opts.Config.Actions),
			"mcp_enabled":   s.opts.Config.MCP.Enabled,
			"mcp_port":      s.opts.Config.MCP.Port,
			"port":          s.opts.Config.Port,
			"source_id":     s.opts.Config.SourceID,
			"cluster":       s.opts.Config.Cluster,
		}
	}
	if cp, ok := s.opts.EventLog.(chain); ok {
		status["hash_chain"] = true
		if tips, err := cp.ChainTips(r.Context()); err == nil {
			status["chain_tips"] = len(tips)
		}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.sse == nil || s.opts.Router == nil {
		writeError(w, http.StatusServiceUnavailable, "event tap unavailable: router not configured")
		return
	}
	q := r.URL.Query()
	c := q.Get("consumer")
	if c == "" {
		c = "default"
	}
	q.Set("consumer", "tap:"+c)
	r.URL.RawQuery = q.Encode()
	s.sse.ServeHTTP(w, r)
}

func jsonDecoder(r io.Reader) *json.Decoder { return json.NewDecoder(r) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
