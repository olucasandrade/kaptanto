package cmd

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/olucasandrade/kaptanto/internal/actionstate"
	"github.com/olucasandrade/kaptanto/internal/admin"
	"github.com/olucasandrade/kaptanto/internal/audit"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/dlq"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/router"
	"github.com/olucasandrade/kaptanto/internal/version"
)

type auditRuntime struct {
	signer         *audit.Signer
	checkpointFile string
	pubKeyFile     string
	interval       time.Duration
	provider       audit.ChainProvider
	log            *slog.Logger
}

func resolveAuditPaths(cfg *config.Config) (keyPath, pubPath, cpFile string, interval time.Duration, err error) {
	keyPath = cfg.Audit.SignKey
	if keyPath == "" {
		keyPath = filepath.Join(cfg.DataDir, "audit.key")
	}
	pubPath = audit.PublicKeyPath(keyPath)
	cpFile = cfg.Audit.CheckpointFile
	if cpFile == "" {
		cpFile = filepath.Join(cfg.DataDir, "checkpoints.ndjson")
	}
	interval = 5 * time.Minute
	if cfg.Audit.CheckpointInterval != "" {
		interval, err = time.ParseDuration(cfg.Audit.CheckpointInterval)
		if err != nil {
			return "", "", "", 0, fmt.Errorf("parse audit checkpoint interval %q: %w", cfg.Audit.CheckpointInterval, err)
		}
		if interval <= 0 {
			return "", "", "", 0, fmt.Errorf("audit checkpoint interval must be positive")
		}
	}
	return keyPath, pubPath, cpFile, interval, nil
}

// prepareAuditRuntime ensures the signing key exists and returns a checkpoint
// writer runtime when the event log supports chain tips (Badger).
func prepareAuditRuntime(cfg *config.Config) (*auditRuntime, string, string, error) {
	keyPath, pubPath, cpFile, interval, err := resolveAuditPaths(cfg)
	if err != nil {
		return nil, "", "", err
	}
	signer, err := audit.EnsureKey(keyPath)
	if err != nil {
		return nil, "", "", err
	}
	return &auditRuntime{
		signer:         signer,
		checkpointFile: cpFile,
		pubKeyFile:     pubPath,
		interval:       interval,
		log:            slog.Default(),
	}, cpFile, pubPath, nil
}

// attachProvider wires the chain provider if the event log implements it.
func (a *auditRuntime) attachProvider(el eventlog.EventLog) {
	if a == nil {
		return
	}
	if p, ok := el.(audit.ChainProvider); ok {
		a.provider = p
	}
}

func (a *auditRuntime) Run(ctx context.Context) error {
	if a == nil || a.provider == nil || a.signer == nil {
		<-ctx.Done()
		return nil
	}
	return audit.RunWriter(ctx, a.provider, a.checkpointFile, a.interval, a.signer, a.log)
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func openAdminServer(
	cfg *config.Config,
	el eventlog.EventLog,
	rtr *router.Router,
	metrics *observability.KaptantoMetrics,
	healthHandler http.Handler,
	dlqStore dlq.Store,
	actionStore actionstate.Store,
	retention time.Duration,
) (*admin.Server, error) {
	if cfg.Admin.Addr == "" {
		return nil, nil
	}
	host, _, err := net.SplitHostPort(cfg.Admin.Addr)
	if err != nil {
		return nil, fmt.Errorf("admin: invalid admin-addr %q: %w", cfg.Admin.Addr, err)
	}
	loopback := isLoopbackHost(host)
	if !loopback && !cfg.Admin.AllowRemote {
		return nil, fmt.Errorf("admin: refusing to bind non-loopback address %q without admin.allow-remote=true", cfg.Admin.Addr)
	}
	tlsCfg, err := buildServerTLSConfig(cfg.ServerTLS)
	if err != nil {
		return nil, fmt.Errorf("admin: %w", err)
	}
	if !loopback {
		if cfg.Insecure || tlsCfg == nil || cfg.AuthToken == "" {
			return nil, fmt.Errorf("admin: non-loopback bind requires TLS (server-tls) and auth token (--auth-token / KAPTANTO_AUTH_TOKEN), and cannot be used with --insecure")
		}
	} else {
		if tlsCfg == nil && !cfg.Insecure {
			return nil, fmt.Errorf("admin: requires TLS (--tls-cert/--tls-key) or --insecure for loopback development")
		}
		if cfg.AuthToken == "" && !cfg.Insecure {
			return nil, fmt.Errorf("admin: requires --auth-token or KAPTANTO_AUTH_TOKEN unless --insecure is set")
		}
		if cfg.Insecure {
			slog.Warn("SECURITY WARNING: admin API running without TLS/auth (--insecure). Admin endpoints expose row data and replay control.",
				"addr", cfg.Admin.Addr)
		}
	}

	keyPath, pubPath, cpFile, _, err := resolveAuditPaths(cfg)
	if err != nil {
		return nil, err
	}
	_ = keyPath
	if cpFile == "" {
		cpFile = resolveDefaultCheckpointFile(cfg)
	}

	var hh http.Handler
	if healthHandler != nil {
		hh = healthHandler
	}
	srcType := cfg.SourceType()
	srv, err := admin.New(admin.Options{
		Addr:           cfg.Admin.Addr,
		AuthToken:      cfg.AuthToken,
		TLS:            tlsCfg,
		Insecure:       cfg.Insecure,
		AllowRemote:    cfg.Admin.AllowRemote,
		MaxReplayJobs:  cfg.Admin.MaxReplayJobs,
		Version:        version.Version,
		Output:         cfg.Output,
		SourceType:     srcType,
		DataDir:        cfg.DataDir,
		Retention:      retention,
		EventLog:       el,
		NumPartitions:  numEventLogPartitions,
		Router:         rtr,
		Metrics:        metrics,
		HealthHandler:  hh,
		Config:         cfg,
		DLQ:            dlqStore,
		ActionStore:    actionStore,
		CheckpointFile: cpFile,
		PublicKeyFile:  pubPath,
		Logger:         slog.Default(),
	})
	if err != nil {
		return nil, err
	}
	return srv, nil
}

func resolveDefaultCheckpointFile(cfg *config.Config) string {
	if cfg.Audit.CheckpointFile != "" {
		return cfg.Audit.CheckpointFile
	}
	return filepath.Join(cfg.DataDir, "checkpoints.ndjson")
}

// registerCaptureMetrics attaches an append observer that increments capture
// metrics by table/operation (and backfill rows for snapshot reads).
func registerCaptureMetrics(el eventlog.EventLog, m *observability.KaptantoMetrics) {
	if m == nil {
		return
	}
	obs, ok := el.(eventlog.AppendObservable)
	if !ok {
		return
	}
	obs.RegisterObserver(captureObserver{m: m})
}

type captureObserver struct {
	m *observability.KaptantoMetrics
}

func (o captureObserver) ObserveAppend(evs []*event.ChangeEvent, _ []uint64) {
	for _, ev := range evs {
		if ev == nil || ev.Operation == event.OpControl {
			continue
		}
		name := ev.Table
		if ev.Schema != "" {
			name = ev.Schema + "." + ev.Table
		}
		o.m.EventsCapturedTotal.WithLabelValues(name, string(ev.Operation)).Inc()
		if ev.Operation == event.OpRead && isSnapshotMetadata(ev) {
			o.m.BackfillRowsTotal.WithLabelValues(name).Inc()
		}
	}
}

func isSnapshotMetadata(ev *event.ChangeEvent) bool {
	if ev == nil || ev.Metadata == nil {
		return false
	}
	b, _ := ev.Metadata["snapshot"].(bool)
	return b
}

var _ = tls.VersionTLS12
