package listen

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	grpcproto "github.com/olucasandrade/kaptanto/internal/output/grpc/proto"
)

// Source yields change records until ctx is cancelled or the stream ends.
type Source interface {
	Run(ctx context.Context, emit func(Record) error) error
}

// SSESource reads ChangeEvents from an SSE endpoint (direct /events or admin tap).
type SSESource struct {
	HTTPClient *http.Client
	URL        string // full URL including path
	Token      string
	Params     map[string]string // consumer, tables, operations
}

func (s *SSESource) Run(ctx context.Context, emit func(Record) error) error {
	u, err := url.Parse(s.URL)
	if err != nil {
		return err
	}
	q := u.Query()
	for k, v := range s.Params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("SSE stream %s: HTTP %d: %s", u.Redacted(), resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return readSSE(resp.Body, emit)
}

func readSSE(r io.Reader, emit func(Record) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var dataLines []string
	flush := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		raw := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		rec, err := ParseRecord([]byte(raw))
		if err != nil {
			return nil // ignore non-event frames
		}
		return emit(rec)
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment/keepalive
		}
		if strings.HasPrefix(line, "data:") {
			v := strings.TrimPrefix(line, "data:")
			v = strings.TrimPrefix(v, " ")
			dataLines = append(dataLines, v)
		}
		// id/event/retry lines are not needed: ChangeEvent.id is inside JSON.
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return flush()
}

// StdinSource reads NDJSON ChangeEvents (e.g. from `kaptanto --output stdout |`).
type StdinSource struct {
	Reader io.Reader
}

func (s *StdinSource) Run(ctx context.Context, emit func(Record) error) error {
	r := s.Reader
	if r == nil {
		r = os.Stdin
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		rec, err := ParseRecord([]byte(line))
		if err != nil {
			continue
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
	return sc.Err()
}

// GRPCSource consumes the Subscribe server-streaming RPC.
type GRPCSource struct {
	Target     string // host:port or scheme://host:port
	Token      string
	Consumer   string
	Tables     []string
	Operations []string
	Config     *tls.Config // nil + Insecure selects plaintext
	Insecure   bool
}

func (s *GRPCSource) Run(ctx context.Context, emit func(Record) error) error {
	target := s.Target
	insecureConn := s.Insecure
	switch {
	case strings.HasPrefix(target, "grpcs://"):
		target = strings.TrimPrefix(target, "grpcs://")
		insecureConn = false
	case strings.HasPrefix(target, "grpc://"):
		target = strings.TrimPrefix(target, "grpc://")
		insecureConn = true
	case strings.HasPrefix(target, "https://"):
		target = strings.TrimPrefix(target, "https://")
		insecureConn = false
	case strings.HasPrefix(target, "http://"):
		target = strings.TrimPrefix(target, "http://")
		insecureConn = true
	}
	var creds credentials.TransportCredentials
	if insecureConn {
		creds = insecure.NewCredentials()
	} else {
		cfg := s.Config
		if cfg == nil {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		creds = credentials.NewTLS(cfg)
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds), grpc.WithDefaultCallOptions(grpc.ForceCodec(grpcproto.JSONCodec{})))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if s.Token != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+s.Token)
	}
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{StreamName: "Subscribe", ServerStreams: true, ClientStreams: false}, "/kaptanto.v1.CdcStream/Subscribe")
	if err != nil {
		return err
	}
	if err := stream.SendMsg(&grpcproto.SubscribeRequest{
		ConsumerId: s.Consumer,
		Tables:     s.Tables,
		Operations: s.Operations,
	}); err != nil {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	for {
		msg := new(grpcproto.ChangeEvent)
		err := stream.RecvMsg(msg)
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		raw := msg.Payload
		if len(raw) == 0 {
			// Fall back to minimal JSON if payload absent (shouldn't happen).
			b, _ := json.Marshal(map[string]any{"id": msg.Id, "operation": msg.Operation, "table": msg.Table})
			raw = b
		}
		rec, err := ParseRecord(raw)
		if err != nil {
			continue
		}
		if err := emit(rec); err != nil {
			return err
		}
	}
}

// BuildTLSConfig constructs a client tls.Config from CA/cert/key/skip flags.
func BuildTLSConfig(caFile, certFile, keyFile string, skipVerify bool) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: skipVerify} //nolint:gosec // explicit opt-in
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no valid certificates in %s", caFile)
		}
		cfg.RootCAs = pool
	}
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load client cert/key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// NewStreamHTTPClient builds an HTTP client for long-lived streams.
func NewStreamHTTPClient(tlsCfg *tls.Config) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: tr}
}
