// Copyright © 2020 Ulrich Anhalt <ulrich.anhalt@gmail.com>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package cmd implements the hana_sql_exporter command line.
package cmd

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/prometheus/common/version"
	"github.com/spf13/cobra"
)

const exporterName = "hana_sql_exporter"

// rootOptions are shared by all subcommands.
type rootOptions struct {
	configFile string
	logLevel   string
	logFormat  string
	logger     *slog.Logger
}

// Execute runs the command line and returns the process exit code.
func Execute() int {
	if err := newRootCmd().Execute(); err != nil {
		return 1
	}
	return 0
}

func newRootCmd() *cobra.Command {
	o := &rootOptions{}
	root := &cobra.Command{
		Use:   exporterName,
		Short: "Prometheus exporter for SAP HANA, driven by configurable SQL queries",
		Long: `hana_sql_exporter runs the SQL queries of its config file against SAP HANA tenants
and exposes the results as Prometheus metrics. The first column of a query is the
sample value; every further column becomes a label.`,
		Version:       version.Info(),
		SilenceUsage:  true,
		SilenceErrors: false,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			logger, err := newLogger(o.logLevel, o.logFormat, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			o.logger = logger
			slog.SetDefault(logger)
			return nil
		},
	}
	root.SetVersionTemplate("{{.Version}}\n")
	f := root.PersistentFlags()
	f.StringVarP(&o.configFile, "config", "c", exporterName+".toml", "path of the config file")
	f.StringVar(&o.logLevel, "log.level", "info", "log level: debug, info, warn or error")
	f.StringVar(&o.logFormat, "log.format", "logfmt", "log format: logfmt or json")

	root.AddCommand(newWebCmd(o), newCheckCmd(o))
	return root
}

func newLogger(level, format string, w io.Writer) (*slog.Logger, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("invalid --log.level %q: %w", level, err)
	}
	opts := &slog.HandlerOptions{Level: lvl}
	switch format {
	case "logfmt":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("invalid --log.format %q: must be logfmt or json", format)
	}
}
