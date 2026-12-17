package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/olucasandrade/kaptanto/internal/adminclient"
	"github.com/olucasandrade/kaptanto/internal/tui"
)

func newTuiCmd() *cobra.Command {
	var cf clientFlags
	cmd := &cobra.Command{
		Use:   "tui",
		Short: "Interactive terminal control plane: live metrics, stream, rewind, replay, verify, DLQ, actions, doctor",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := adminclient.New(adminclient.Options{
				BaseURL: cf.url, Token: cf.token, CAFile: cf.ca, CertFile: cf.cert, KeyFile: cf.key, SkipVerify: cf.skipVerify,
			})
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			checkCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, err = c.Status(checkCtx)
			cancel()
			if err != nil {
				return fmt.Errorf("cannot reach admin API at %s: %w (start kaptanto with --admin-addr 127.0.0.1:7656)", c.BaseURL(), err)
			}
			app := tui.NewApp(c)
			return app.Run(ctx, cmd.OutOrStdout())
		},
	}
	addClientFlags(cmd, &cf)
	return cmd
}
