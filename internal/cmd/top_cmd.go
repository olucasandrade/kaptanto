package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/olucasandrade/kaptanto/internal/adminclient"
	"github.com/olucasandrade/kaptanto/internal/top"
	"github.com/olucasandrade/kaptanto/internal/tui"
)

//nolint:gocyclo // CLI flag wiring and polling loop branches
func isTTYWriter(w interface{}) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && (st.Mode()&os.ModeCharDevice) != 0
}

//nolint:gocyclo // CLI flag wiring, TUI detection, and polling loop
func newTopCmd() *cobra.Command {
	var cf clientFlags
	var interval time.Duration
	var once, plain, asJSON bool
	cmd := &cobra.Command{
		Use:   "top",
		Short: "Live terminal dashboard of pipeline throughput, lag, DLQ, and actions",
		Long: "Polls the Prometheus /metrics and /healthz endpoints of a running Kaptanto instance.\n" +
			"Use --metrics-addr on stdout pipelines (or any output) to expose these endpoints.",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := adminclient.New(adminclient.Options{
				BaseURL: cf.url, Token: cf.token, CAFile: cf.ca, CertFile: cf.cert, KeyFile: cf.key, SkipVerify: cf.skipVerify, Timeout: 10 * time.Second,
			})
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			// When stdout is an interactive terminal and --url points at a live
			// admin API, launch the full interactive TUI (stream/rewind/replay/
			// verify/DLQ/actions/doctor). Otherwise fall back to metrics polling.
			if !once && !asJSON && !plain {
				if isTTYWriter(cmd.OutOrStdout()) {
					sctx, scancel := context.WithTimeout(ctx, 3*time.Second)
					if _, serr := c.Status(sctx); serr == nil {
						scancel()
						return tui.NewApp(c).Run(ctx, cmd.OutOrStdout())
					}
					scancel()
				}
			}

			fetch := func() (top.Snapshot, error) {
				fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				req, err := c.NewRequest(fctx, http.MethodGet, "/metrics", nil)
				if err != nil {
					return top.Snapshot{}, err
				}
				resp, err := c.HTTPClient().Do(req)
				if err != nil {
					return top.Snapshot{}, fmt.Errorf("fetch /metrics from %s: %w (hint: start kaptanto with --metrics-addr 127.0.0.1:7657 or use an output that serves observability endpoints)", c.BaseURL(), err)
				}
				defer func() { _ = resp.Body.Close() }()
				if resp.StatusCode != http.StatusOK {
					return top.Snapshot{}, fmt.Errorf("GET /metrics: HTTP %d", resp.StatusCode)
				}
				samples, err := top.ParseMetrics(resp.Body)
				if err != nil {
					return top.Snapshot{}, err
				}
				healthOK := false
				if hreq, err := c.NewRequest(fctx, http.MethodGet, "/healthz", nil); err == nil {
					if hresp, err := c.HTTPClient().Do(hreq); err == nil {
						healthOK = hresp.StatusCode == http.StatusOK
						_ = hresp.Body.Close()
					}
				}
				snap := top.Aggregate(samples, time.Now(), nil)
				snap.HealthOK = healthOK
				return snap, nil
			}

			if once || asJSON {
				snap, err := fetch()
				if err != nil {
					return err
				}
				if asJSON {
					b, _ := json.MarshalIndent(snap, "", "  ")
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
					return nil
				}
				top.Render(cmd.OutOrStdout(), snap, false)
				return nil
			}

			isTTY := false
			if f, ok := cmd.OutOrStdout().(*os.File); ok {
				if st, err := f.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) != 0 {
					isTTY = true
				}
			}
			interactive := isTTY && !plain
			if interval <= 0 {
				interval = time.Second
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			var prev *top.Snapshot
			for {
				snap, err := fetch()
				if err != nil {
					if ctx.Err() != nil {
						return nil
					}
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "top: %v\n", err)
				} else {
					var prevCopy *top.Snapshot
					if prev != nil {
						prevCopy = prev
					}
					// Re-aggregate with delta when previous snapshot exists.
					if prevCopy != nil && !snap.At.Equal(prevCopy.At) {
						// Aggregate already had prev=nil; compute rate from totals.
						dt := snap.At.Sub(prevCopy.At).Seconds()
						if dt > 0 {
							snap.EventsPerSec = (snap.EventsTotal - prevCopy.EventsTotal) / dt
						}
					}
					if file, ok := cmd.OutOrStdout().(*os.File); ok && interactive {
						snap.PrevAt = time.Time{}
						if prev != nil {
							snap.PrevAt = prev.At
						}
						tui.RenderMetrics(file, cf.url, snap)
					} else {
						top.Render(cmd.OutOrStdout(), snap, false)
					}
					cp := snap
					prev = &cp
				}
				select {
				case <-ctx.Done():
					if interactive {
						_, _ = fmt.Fprint(cmd.OutOrStdout(), "\033[?25h")
					}
					return nil
				case <-ticker.C:
				}
			}
		},
	}
	addClientFlags(cmd, &cf)
	cmd.Flags().Lookup("url").DefValue = "http://127.0.0.1:7654"
	_ = cmd.Flags().Set("url", "http://127.0.0.1:7654")
	cmd.Flags().DurationVar(&interval, "interval", time.Second, "refresh interval")
	cmd.Flags().BoolVar(&once, "once", false, "print one snapshot and exit")
	cmd.Flags().BoolVar(&plain, "plain", false, "disable interactive screen clearing")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output one snapshot as JSON")
	return cmd
}
