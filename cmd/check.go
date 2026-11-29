package cmd

import (
	"context"
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/razims/hana_sql_exporter/internal/collector"
	"github.com/razims/hana_sql_exporter/internal/config"
)

func newCheckCmd(o *rootOptions) *cobra.Command {
	var (
		connect bool
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Validate the config file and optionally test tenants and queries",
		Long: `check validates the config file. With --connect it also connects to every
tenant and runs every eligible query once, printing the outcome. The exit code is
non-zero if anything fails.`,
		Example: `  hana_sql_exporter check --config hana_sql_exporter.toml
  hana_sql_exporter check --config hana_sql_exporter.toml --connect`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			cfg, err := config.Load(o.configFile)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "config %s is valid: %d tenants, %d metrics\n", o.configFile, len(cfg.Tenants), len(cfg.Metrics))
			if !connect {
				return nil
			}

			exp, err := collector.New(cfg, collector.Options{Timeout: timeout, Logger: o.logger})
			if err != nil {
				return err
			}
			defer func() { _ = exp.Close() }()
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			rep := exp.Probe(ctx)

			failed := false
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "\nTENANT\tSTATUS\tERROR")
			for _, t := range rep.Tenants {
				status, msg := "up", ""
				if !t.Up {
					status, msg, failed = "DOWN", t.Err.Error(), true
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", t.Name, status, msg)
			}
			_, _ = fmt.Fprintln(tw, "\nMETRIC\tTENANT\tSCHEMA\tSAMPLES\tDURATION\tRESULT")
			for _, q := range rep.Queries {
				result := "ok"
				if q.Err != nil {
					result, failed = fmt.Sprintf("FAILED (%s): %v", q.Reason, q.Err), true
				} else if q.NullRows > 0 {
					result = fmt.Sprintf("ok (%d NULL rows skipped)", q.NullRows)
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", q.Metric, q.Tenant, q.Schema,
					len(q.Samples), q.Duration.Round(time.Millisecond), result)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if failed {
				return errors.New("check failed")
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&connect, "connect", false, "connect to all tenants and run every eligible query once")
	f.DurationVar(&timeout, "timeout", 30*time.Second, "overall timeout for --connect")
	return cmd
}
