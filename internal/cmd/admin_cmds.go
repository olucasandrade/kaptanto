package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/olucasandrade/kaptanto/internal/admin"
	"github.com/olucasandrade/kaptanto/internal/adminclient"
	"github.com/olucasandrade/kaptanto/internal/audit"
	"github.com/olucasandrade/kaptanto/internal/rewindapply"
)

type clientFlags struct {
	url        string
	token      string
	ca         string
	cert       string
	key        string
	skipVerify bool
}

func addClientFlags(cmd *cobra.Command, cf *clientFlags) {
	cmd.Flags().StringVar(&cf.url, "url", "http://127.0.0.1:7656", "admin API base URL")
	cmd.Flags().StringVar(&cf.token, "token", os.Getenv("KAPTANTO_AUTH_TOKEN"), "admin API bearer token (default $KAPTANTO_AUTH_TOKEN)")
	cmd.Flags().StringVar(&cf.ca, "ca", "", "CA certificate PEM for admin API TLS")
	cmd.Flags().StringVar(&cf.cert, "client-cert", "", "client certificate PEM for admin API mTLS")
	cmd.Flags().StringVar(&cf.key, "client-key", "", "client key PEM for admin API mTLS")
	cmd.Flags().BoolVar(&cf.skipVerify, "tls-skip-verify", false, "skip admin API TLS certificate verification (testing only)")
}

func (cf clientFlags) client() (*adminclient.Client, error) {
	return adminclient.New(adminclient.Options{
		BaseURL:    cf.url,
		Token:      cf.token,
		CAFile:     cf.ca,
		CertFile:   cf.cert,
		KeyFile:    cf.key,
		SkipVerify: cf.skipVerify,
	})
}

func newRewindCmd() *cobra.Command {
	var cf clientFlags
	var table, at, key, format, apply string
	var allowPartial, syncDeletes, yes bool
	cmd := &cobra.Command{
		Use:   "rewind",
		Short: "Reconstruct table state at a point in time from the live event tape",
		Long: "Queries the running Kaptanto admin API to reconstruct table rows as of --at.\n" +
			"Prints JSONL/SQL by default, or applies the restoration to a target Postgres with --apply.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if table == "" {
				return errors.New("--table is required")
			}
			if at == "" {
				return errors.New("--at is required (RFC3339 timestamp or duration like 10m)")
			}
			c, err := cf.client()
			if err != nil {
				return err
			}
			reqFormat := format
			if apply != "" {
				if format != "" && format != "jsonl" {
					return errors.New("--apply requires jsonl output (omit --format or use --format jsonl)")
				}
				reqFormat = "jsonl"
			}
			q := url.Values{}
			q.Set("table", table)
			q.Set("at", at)
			if key != "" {
				q.Set("key", key)
			}
			if reqFormat != "" {
				q.Set("format", reqFormat)
			}
			if allowPartial {
				q.Set("allow_partial", "1")
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			resp, err := c.Rewind(ctx, q)
			if err != nil {
				return err
			}
			defer func() { _ = resp.Body.Close() }()
			if apply == "" {
				if resp.Header.Get("X-Kaptanto-Tape-Earliest") != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "tape coverage: %s .. %s (snapshot_complete=%s)\n",
						resp.Header.Get("X-Kaptanto-Tape-Earliest"),
						resp.Header.Get("X-Kaptanto-Tape-Latest"),
						resp.Header.Get("X-Kaptanto-Table-Snapshot-Complete"))
				}
				_, err := io.Copy(cmd.OutOrStdout(), resp.Body)
				return err
			}
			if syncDeletes && !yes {
				return errors.New("--sync-deletes requires --yes (it deletes live rows absent from the reconstructed state)")
			}
			if syncDeletes && resp.Header.Get("X-Kaptanto-Table-Snapshot-Complete") != "true" {
				return errors.New("--sync-deletes refused: tape has no complete snapshot baseline for this table")
			}
			lines, err := rewindapply.DecodeLines(resp.Body)
			if err != nil {
				return err
			}
			summary, err := rewindapply.Apply(cmd.Context(), apply, table, lines, syncDeletes)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "applied rewind to %s: %d upserts, %d deletes\n", table, summary.Upserts, summary.Deletes)
			return nil
		},
	}
	cmd.Flags().StringVar(&table, "table", "", "qualified table name, e.g. public.orders")
	cmd.Flags().StringVar(&at, "at", "", "target time: RFC3339 timestamp or duration ago (e.g. 10m)")
	cmd.Flags().StringVar(&key, "key", "", "primary key JSON, e.g. '{\"id\":42}'")
	cmd.Flags().StringVar(&format, "format", "", "output format: jsonl (default) or sql")
	cmd.Flags().BoolVar(&allowPartial, "allow-partial", false, "allow targets outside tape coverage / absent keys")
	cmd.Flags().StringVar(&apply, "apply", "", "apply the reconstructed state to this Postgres DSN in one transaction")
	cmd.Flags().BoolVar(&syncDeletes, "sync-deletes", false, "also delete live rows absent from reconstructed state (requires complete snapshot baseline and --yes)")
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm destructive --sync-deletes operation")
	addClientFlags(cmd, &cf)
	return cmd
}

func newReplayCmd() *cobra.Command {
	var cf clientFlags
	var from, to, target string
	var tables, operations, keys []string
	var dryRun, continueOnError bool
	cmd := &cobra.Command{
		Use:   "replay",
		Short: "Replay historical tape events into the live sink or actions",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := cf.client()
			if err != nil {
				return err
			}
			req := admin.ReplayRequest{
				From: from, To: to, Tables: tables, Operations: operations, Keys: keys,
				Target: target, DryRun: dryRun, ContinueOnError: continueOnError,
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			st, err := c.SubmitReplay(ctx, req)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "replay job %s queued\n", st.ID)
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				cur, err := c.GetReplay(context.Background(), st.ID)
				if err != nil {
					return err
				}
				st = cur
				switch st.Status {
				case "succeeded":
					printReplayResult(cmd, st)
					return nil
				case "failed":
					printReplayResult(cmd, st)
					return fmt.Errorf("replay job %s failed: %s", st.ID, st.Error)
				case "cancelled":
					printReplayResult(cmd, st)
					return fmt.Errorf("replay job %s cancelled", st.ID)
				}
				select {
				case <-ctx.Done():
					cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					_, _ = c.CancelReplay(cctx, st.ID)
					cancel()
					// give server a moment, then return cancellation
					time.Sleep(300 * time.Millisecond)
					return fmt.Errorf("replay cancelled")
				case <-ticker.C:
				}
			}
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "start of replay window (RFC3339 or duration ago); empty = tape start")
	cmd.Flags().StringVar(&to, "to", "", "end of replay window (RFC3339 or duration ago); empty = now")
	cmd.Flags().StringSliceVar(&tables, "tables", nil, "table glob filters")
	cmd.Flags().StringSliceVar(&operations, "operations", nil, "operation filters (insert,update,delete,read)")
	cmd.Flags().StringSliceVar(&keys, "keys", nil, "primary key JSON filters")
	cmd.Flags().StringVar(&target, "target", "primary", "replay target: primary | actions | action:<name>")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "scan and match without delivering")
	cmd.Flags().BoolVar(&continueOnError, "continue-on-error", false, "skip failed deliveries and keep going")
	addClientFlags(cmd, &cf)
	return cmd
}

func printReplayResult(cmd *cobra.Command, st *admin.ReplayJobStatus) {
	b, _ := json.MarshalIndent(st, "", "  ")
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
}

func newVerifyCmd() *cobra.Command {
	var cf clientFlags
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify the tamper-evident event log hash chain and signed checkpoints",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := cf.client()
			if err != nil {
				return err
			}
			resp, err := c.Verify(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				b, _ := json.MarshalIndent(resp, "", "  ")
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			} else {
				if resp.Error != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "verify error: %s\n", resp.Error)
				}
				if resp.Chain != nil {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "hash chain: ok=%t checked=%d root=%s mismatches=%d\n",
						resp.Chain.OK, resp.Chain.Checked, resp.Chain.RootHash, len(resp.Chain.Mismatches))
					for _, m := range resp.Chain.Mismatches {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  mismatch partition=%d seq=%d kind=%s %s\n", m.Partition, m.Seq, m.Kind, m.Detail)
					}
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "checkpoints checked: %d issues: %d\n", resp.CheckpointsChecked, len(resp.Issues))
				for _, is := range resp.Issues {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  issue partition=%d seq=%d kind=%s %s\n", is.Partition, is.Seq, is.Kind, is.Detail)
				}
				if resp.OK {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "OK")
				} else {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "VERIFICATION FAILED")
				}
			}
			if !resp.OK {
				return errors.New("verification failed")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON report")
	addClientFlags(cmd, &cf)
	cmd.AddCommand(newVerifyKeygenCmd())
	return cmd
}

func newVerifyKeygenCmd() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Generate an Ed25519 checkpoint signing key pair",
		RunE: func(cmd *cobra.Command, args []string) error {
			signer, err := audit.EnsureKey(out)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "private key: %s\npublic key: %s\nkey id: %s\n", out, audit.PublicKeyPath(out), signer.KeyID)
			return nil
		},
	}
	cmd.Flags().StringVar(&out, "out", "./audit.key", "private key output path")
	return cmd
}

func newDLQCmd() *cobra.Command {
	var cf clientFlags
	cmd := &cobra.Command{
		Use:   "dlq",
		Short: "Inspect dead-lettered events via the admin API",
	}
	var consumer, table string
	var limit int
	list := &cobra.Command{
		Use:   "list",
		Short: "List dead-lettered entries",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := cf.client()
			if err != nil {
				return err
			}
			entries, err := c.DLQList(cmd.Context(), consumer, table, limit)
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(entries, "", "  ")
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			return nil
		},
	}
	list.Flags().StringVar(&consumer, "consumer", "", "filter by consumer id")
	list.Flags().StringVar(&table, "table", "", "filter by table")
	list.Flags().IntVar(&limit, "limit", 100, "max entries")
	addClientFlags(list, &cf)

	show := &cobra.Command{
		Use:   "show <id>",
		Short: "Show one dead-lettered entry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := cf.client()
			if err != nil {
				return err
			}
			e, err := c.DLQGet(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(e, "", "  ")
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			return nil
		},
	}
	addClientFlags(show, &cf)

	del := &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete one dead-lettered entry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := cf.client()
			if err != nil {
				return err
			}
			if err := c.DLQDelete(cmd.Context(), args[0]); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "deleted %s\n", args[0])
			return nil
		},
	}
	addClientFlags(del, &cf)

	var replayTarget string
	replayCmd := &cobra.Command{
		Use:   "replay <id>",
		Short: "Replay one dead-lettered entry to the pipeline sink or actions",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := cf.client()
			if err != nil {
				return err
			}
			out, err := c.DLQReplay(cmd.Context(), args[0], replayTarget)
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(out, "", "  ")
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			return nil
		},
	}
	replayCmd.Flags().StringVar(&replayTarget, "target", "primary", "replay target: primary | actions | action:<name>")
	addClientFlags(replayCmd, &cf)
	cmd.AddCommand(list, show, del, replayCmd)
	return cmd
}
