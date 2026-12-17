package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/listen"
)

//nolint:gocyclo // CLI flag wiring and source selection branches
func newListenCmd() *cobra.Command {
	var tap, stream, url, token, ca, cert, key string
	var topics string
	var subscription, queue string
	var consumer, forwardURL, secret, dbPath string
	var operations []string
	var maxAttempts int
	var noTUI, skipVerify bool
	cmd := &cobra.Command{
		Use:   "listen",
		Short: "Attach to any Kaptanto stream and forward changes to a local webhook with replayable delivery logs",
		Long: "Attaches to the universal admin tap (--tap) or directly to an SSE, gRPC, Kafka, NATS,\n" +
			"SQS, Pub/Sub, RabbitMQ, or stdin stream and POSTs signed events to --forward.\n" +
			"Every delivery is stored in a local SQLite log for inspection and replay.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(forwardURL) == "" {
				return fmt.Errorf("--forward is required (e.g. --forward http://localhost:3000/webhooks)")
			}
			tables, _ := cmd.Flags().GetStringSlice("tables")
			tlsCfg, err := listen.BuildTLSConfig(ca, cert, key, skipVerify)
			if err != nil {
				return err
			}
			tablesArg := strings.Join(tables, ",")
			opsArg := strings.Join(operations, ",")

			var src listen.Source
			switch {
			case strings.TrimSpace(tap) != "":
				tapURL := strings.TrimRight(strings.TrimSpace(tap), "/") + "/admin/v1/stream"
				src = &listen.SSESource{
					HTTPClient: listen.NewStreamHTTPClient(tlsCfg),
					URL:        tapURL,
					Token:      token,
					Params:     map[string]string{"consumer": consumer, "tables": tablesArg, "operations": opsArg},
				}
			case stream == "sse":
				u := url
				if u == "" {
					u = "http://127.0.0.1:7654"
				}
				if !strings.Contains(strings.TrimPrefix(strings.TrimPrefix(u, "http://"), "https://"), "/") {
					u = strings.TrimRight(u, "/") + "/events"
				}
				src = &listen.SSESource{
					HTTPClient: listen.NewStreamHTTPClient(tlsCfg),
					URL:        u,
					Token:      token,
					Params:     map[string]string{"consumer": consumer, "tables": tablesArg, "operations": opsArg},
				}
			case stream == "grpc":
				u := url
				if u == "" {
					u = "http://127.0.0.1:7654"
				}
				insecureGRPC := strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "grpc://")
				src = &listen.GRPCSource{
					Target: u, Token: token, Consumer: consumer,
					Tables: tables, Operations: operations,
					Config: tlsCfg, Insecure: insecureGRPC,
				}
			case stream == "stdin":
				src = &listen.StdinSource{Reader: os.Stdin}
			case stream == "kafka" || stream == "nats" || stream == "sqs" || stream == "pubsub" || stream == "rabbitmq":
				cfgPath, _ := cmd.Flags().GetString("config")
				if cfgPath == "" {
					return fmt.Errorf("--stream %s requires --config with the matching sinks block", stream)
				}
				cfg, err := config.Load(cfgPath)
				if err != nil {
					return err
				}
				switch stream {
				case "kafka":
					if cfg.Sinks.Kafka == nil {
						return errors.New("--stream kafka requires sinks.kafka in config")
					}
					src = &listen.KafkaSource{Cfg: *cfg.Sinks.Kafka, Topic: topics}
				case "nats":
					if cfg.Sinks.NATS == nil {
						return errors.New("--stream nats requires sinks.nats in config")
					}
					src = &listen.NATSSource{Cfg: *cfg.Sinks.NATS, Subject: topics}
				case "sqs":
					if cfg.Sinks.SQS == nil {
						return errors.New("--stream sqs requires sinks.sqs in config")
					}
					src = &listen.SQSSource{Cfg: *cfg.Sinks.SQS}
				case "pubsub":
					if cfg.Sinks.PubSub == nil {
						return errors.New("--stream pubsub requires sinks.pubsub in config")
					}
					src = &listen.PubSubSource{Cfg: *cfg.Sinks.PubSub, Subscription: subscription}
				case "rabbitmq":
					if cfg.Sinks.RabbitMQ == nil {
						return errors.New("--stream rabbitmq requires sinks.rabbitmq in config")
					}
					src = &listen.RabbitMQSource{Cfg: *cfg.Sinks.RabbitMQ, Queue: queue}
				}
			default:
				return fmt.Errorf("choose --tap <admin-url> or --stream <tap|sse|grpc|kafka|nats|sqs|pubsub|rabbitmq|stdin>")
			}

			if dbPath == "" {
				dbPath = ".kaptanto/listen.db"
			}
			store, err := listen.OpenStore(dbPath)
			if err != nil {
				return err
			}
			defer func() { _ = store.Close() }()

			out := cmd.OutOrStdout()
			isTTY := false
			if f, ok := out.(*os.File); ok {
				if st, err := f.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) != 0 {
					isTTY = true
				}
			}
			fwd := &listen.Forwarder{
				URL:         forwardURL,
				Secret:      secret,
				Client:      &http.Client{Timeout: 15 * time.Second},
				Store:       store,
				MaxAttempts: maxAttempts,
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if isTTY && !noTUI {
				return runInteractiveListen(ctx, src, store, fwd, out)
			}
			renderer := listen.NewRenderer(out, false)
			fwd.OnResult = renderer.Add
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "listening... forwarding to %s (stream=%s)\n", forwardURL, streamOrTap(stream, tap))
			err = src.Run(ctx, func(rec listen.Record) error {
				fwd.Deliver(ctx, rec)
				return nil
			})
			if err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&tap, "tap", "", "admin API URL for the universal event tap (works with any output mode)")
	cmd.Flags().StringVar(&stream, "stream", "", "direct stream source: sse | grpc | kafka | nats | sqs | pubsub | rabbitmq | stdin")
	cmd.Flags().StringVar(&url, "url", "", "stream URL/target (sse/grpc)")
	cmd.Flags().StringVar(&token, "token", os.Getenv("KAPTANTO_AUTH_TOKEN"), "bearer token for admin/SSE/gRPC stream")
	cmd.Flags().StringVar(&ca, "ca", "", "CA certificate PEM for stream TLS")
	cmd.Flags().StringVar(&cert, "client-cert", "", "client certificate PEM for mTLS")
	cmd.Flags().StringVar(&key, "client-key", "", "client key PEM for mTLS")
	cmd.Flags().BoolVar(&skipVerify, "tls-skip-verify", false, "skip TLS certificate verification (testing only)")
	cmd.Flags().StringSliceVar(&operations, "operations", nil, "operation filters (insert,update,delete,read)")
	cmd.Flags().StringVar(&consumer, "consumer", "dev", "consumer id / resume cursor name")
	cmd.Flags().StringVar(&forwardURL, "forward", "", "local URL to forward webhook POSTs to")
	cmd.Flags().StringVar(&secret, "secret", "", "HMAC signing secret for X-Kaptanto-Signature")
	cmd.Flags().StringVar(&dbPath, "db", ".kaptanto/listen.db", "local delivery log SQLite path")
	cmd.Flags().IntVar(&maxAttempts, "max-attempts", 3, "max delivery attempts per event")
	cmd.Flags().BoolVar(&noTUI, "no-tui", false, "disable interactive screen updates and print one line per delivery")
	cmd.Flags().StringVar(&topics, "topic", "", "topic/subject (kafka/nats direct source)")
	cmd.Flags().StringVar(&subscription, "subscription", "", "Pub/Sub subscription id (pubsub direct source)")
	cmd.Flags().StringVar(&queue, "queue", "kaptanto-listen", "RabbitMQ queue name (rabbitmq direct source)")
	return cmd
}

func streamOrTap(stream, tap string) string {
	if tap != "" {
		return "tap"
	}
	return stream
}

func newDeliveriesCmd() *cobra.Command {
	var dbPath, secret string
	var limit int
	var asJSON bool
	root := &cobra.Command{
		Use:   "deliveries",
		Short: "Inspect or replay deliveries logged by `kaptanto listen`",
	}
	open := func() (*listen.Store, error) {
		if dbPath == "" {
			dbPath = ".kaptanto/listen.db"
		}
		return listen.OpenStore(dbPath)
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List recent deliveries",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			items, err := s.List(cmd.Context(), limit)
			if err != nil {
				return err
			}
			if asJSON {
				type view struct {
					listen.DeliveryRecord
					RequestBody string `json:"request_body"`
				}
				views := make([]view, 0, len(items))
				for _, it := range items {
					views = append(views, view{DeliveryRecord: it, RequestBody: string(it.RequestBody)})
				}
				b, _ := json.MarshalIndent(views, "", "  ")
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
				return nil
			}
			for _, it := range items {
				status := "FAIL"
				if it.OK {
					status = fmt.Sprintf("%d", it.StatusCode)
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s  %-4s  %-20s %-8s %s  err=%s\n", it.ID, status, it.CreatedAt.Format(time.RFC3339), it.Operation, it.Table, it.Error)
			}
			return nil
		},
	}
	list.Flags().StringVar(&dbPath, "db", ".kaptanto/listen.db", "local delivery log SQLite path")
	list.Flags().IntVar(&limit, "limit", 50, "max entries")
	list.Flags().BoolVar(&asJSON, "json", false, "output JSON")

	show := &cobra.Command{
		Use:   "show <id>",
		Short: "Show one delivery including payload and response",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			it, err := s.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(map[string]any{
				"id": it.ID, "event_id": it.EventID, "table": it.Table, "operation": it.Operation,
				"url": it.URL, "status_code": it.StatusCode, "attempts": it.Attempts,
				"duration_ms": it.DurationMS, "ok": it.OK, "error": it.Error,
				"response_body": it.ResponseBody, "created_at": it.CreatedAt,
				"request_body": json.RawMessage(it.RequestBody),
			}, "", "  ")
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			return nil
		},
	}
	show.Flags().StringVar(&dbPath, "db", ".kaptanto/listen.db", "local delivery log SQLite path")

	replay := &cobra.Command{
		Use:   "replay <id>",
		Short: "Replay a logged delivery to its original URL",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			orig, err := s.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			fwd := &listen.Forwarder{URL: orig.URL, Secret: secret, Client: &http.Client{Timeout: 15 * time.Second}, Store: s, MaxAttempts: 3}
			res, err := fwd.Replay(cmd.Context(), s, args[0])
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "replayed: status=%d ok=%t attempts=%d error=%s\n", res.StatusCode, res.OK, res.Attempts, res.Error)
			if !res.OK {
				return fmt.Errorf("replay failed")
			}
			return nil
		},
	}
	replay.Flags().StringVar(&dbPath, "db", ".kaptanto/listen.db", "local delivery log SQLite path")
	replay.Flags().StringVar(&secret, "secret", "", "HMAC signing secret")

	purge := &cobra.Command{
		Use:   "purge",
		Short: "Delete all logged deliveries",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			n, err := s.Purge(cmd.Context())
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "purged %d deliveries\n", n)
			return nil
		},
	}
	purge.Flags().StringVar(&dbPath, "db", ".kaptanto/listen.db", "local delivery log SQLite path")
	root.AddCommand(list, show, replay, purge)
	return root
}
