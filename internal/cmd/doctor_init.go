package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/doctor"
	"github.com/olucasandrade/kaptanto/internal/recipes"
)

func newDoctorCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check database and local setup for Kaptanto readiness",
		RunE: func(cmd *cobra.Command, args []string) error {
			source, _ := cmd.Flags().GetString("source")
			if strings.TrimSpace(source) == "" {
				source = os.Getenv("DATABASE_URL")
			}
			if strings.TrimSpace(source) == "" {
				return fmt.Errorf("--source (or DATABASE_URL) is required")
			}
			tables, _ := cmd.Flags().GetStringSlice("tables")
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			res := doctor.Run(ctx, source, tables)
			if asJSON {
				b, _ := json.MarshalIndent(res, "", "  ")
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
			} else {
				doctor.Render(cmd.OutOrStdout(), res)
			}
			if !res.OK {
				return fmt.Errorf("doctor found blocking issues")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON report")
	return cmd
}

func newInitCmd() *cobra.Command {
	var recipeName, out string
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Generate a starter kaptanto.yaml from a recipe",
		RunE: func(cmd *cobra.Command, args []string) error {
			source, _ := cmd.Flags().GetString("source")
			if strings.TrimSpace(source) == "" {
				source = os.Getenv("DATABASE_URL")
			}
			if strings.TrimSpace(source) == "" {
				return fmt.Errorf("--source (or DATABASE_URL) is required")
			}
			tables, _ := cmd.Flags().GetStringSlice("tables")
			if len(tables) == 0 {
				discovered, err := discoverTables(cmd.Context(), source)
				if err != nil {
					return fmt.Errorf("no --tables supplied and table discovery failed: %w", err)
				}
				tables = discovered
			}
			if len(tables) == 0 {
				return fmt.Errorf("no tables found; pass --tables explicitly")
			}
			if recipeName == "" {
				recipeName = "local-webhook"
			}
			cfgYAML, envExample, rec, err := recipes.Generate(source, tables, recipeName)
			if err != nil {
				return err
			}
			// Validate the generated YAML loads and passes basic config checks.
			if _, err := config.ParseYAML(cfgYAML); err != nil {
				return fmt.Errorf("generated config failed validation: %w", err)
			}
			if out == "" {
				out = "kaptanto.yaml"
			}
			if _, err := os.Stat(out); err == nil && !force {
				return fmt.Errorf("%s already exists (use --force to overwrite)", out)
			}
			if err := os.WriteFile(out, cfgYAML, 0o600); err != nil {
				return fmt.Errorf("write %s: %w", out, err)
			}
			envPath := filepath.Join(filepath.Dir(out), ".env.example")
			if _, err := os.Stat(envPath); os.IsNotExist(err) || force {
				if err := os.WriteFile(envPath, []byte(envExample), 0o600); err != nil {
					return fmt.Errorf("write %s: %w", envPath, err)
				}
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "wrote %s (recipe: %s)\n", out, rec.Name)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "tables: %s\n", strings.Join(tables, ", "))
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "next steps:\n%s\n", rec.NextSteps)
			return nil
		},
	}
	cmd.Flags().StringVar(&recipeName, "recipe", "local-webhook", "recipe name (local-webhook, slack-on-paid, audit-trail, mcp-agent)")
	cmd.Flags().StringVar(&out, "out", "kaptanto.yaml", "output config path")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing files")
	return cmd
}

func discoverTables(ctx context.Context, source string) ([]string, error) {
	if strings.HasPrefix(source, "mongodb://") || strings.HasPrefix(source, "mongodb+srv://") {
		return nil, fmt.Errorf("MongoDB table discovery is not supported; pass --tables")
	}
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	conn, err := pgx.Connect(pctx, source)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(pctx, `
SELECT schemaname || '.' || tablename
FROM pg_tables
WHERE schemaname NOT IN ('pg_catalog', 'information_schema')
ORDER BY 1
LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	sort.Strings(out)
	return out, rows.Err()
}

func newRecipesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "recipes",
		Short: "List built-in init recipes",
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, r := range recipes.List() {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-16s %s\n", r.Name, r.Description)
			}
			return nil
		},
	}
}
