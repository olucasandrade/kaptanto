package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/olucasandrade/kaptanto/internal/auth"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/openapi"
)

func openapiHandlerFor(cfg *config.Config) http.Handler {
	oaOpts := openapi.NewGenerateOptions(cfg)
	oaDoc := openapi.Generate(oaOpts)
	oaBytes, err := openapi.MarshalDocument(oaDoc)
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "openapi generation failed", http.StatusInternalServerError)
		})
	}
	return openapi.NewHandler(oaBytes)
}

// buildExtraMetricsServer serves /metrics, /healthz, /openapi.json on
// cfg.MetricsAddr independently of the primary output mode.
func buildExtraMetricsServer(cfg *config.Config, metrics *observability.KaptantoMetrics, healthHandler http.Handler, oaHandler http.Handler) (func(context.Context) error, error) {
	tlsCfg, err := buildServerTLSConfig(cfg.ServerTLS)
	if err != nil {
		return nil, err
	}
	if err := requireServerTLS("metrics", tlsCfg, cfg.Insecure); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	var mh http.Handler
	mh = metrics.Handler()
	hh := healthHandler
	oh := oaHandler
	if cfg.AuthToken != "" && !cfg.Insecure {
		mh = auth.Middleware(cfg.AuthToken, mh)
		if hh != nil {
			hh = auth.Middleware(cfg.AuthToken, hh)
		}
		oh = auth.Middleware(cfg.AuthToken, oh)
	}
	mux.Handle("/metrics", mh)
	if hh != nil {
		mux.Handle("/healthz", hh)
	}
	if oh != nil {
		mux.Handle("/openapi.json", oh)
	}
	srv := newHTTPServer(cfg.MetricsAddr, mux)
	srv.TLSConfig = tlsCfg
	return func(ctx context.Context) error {
		ln, err := net.Listen("tcp", cfg.MetricsAddr)
		if err != nil {
			return fmt.Errorf("metrics server: listen %s: %w", cfg.MetricsAddr, err)
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()
		if tlsCfg != nil {
			if err := srv.ServeTLS(ln, "", ""); err != nil && err != http.ErrServerClosed {
				return fmt.Errorf("metrics server: %w", err)
			}
		} else {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				return fmt.Errorf("metrics server: %w", err)
			}
		}
		return nil
	}, nil
}

// Health probes use short-lived connections separate from replication.
func sourceHealthProbe(cfg *config.Config) observability.HealthProbe {
	kind := cfg.SourceType()
	return observability.HealthProbe{Name: kind, Check: func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if kind == "mongodb" {
			client, err := mongo.Connect(options.Client().ApplyURI(cfg.Source).SetConnectTimeout(2 * time.Second))
			if err != nil {
				return err
			}
			defer func() { _ = client.Disconnect(ctx) }()
			return client.Ping(ctx, nil)
		}
		conn, err := pgx.Connect(ctx, cfg.Source)
		if err != nil {
			return err
		}
		_ = conn.Close(context.Background())
		return nil
	}}
}
