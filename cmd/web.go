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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"
	"github.com/spf13/cobra"

	"github.com/razims/hana_sql_exporter/internal/collector"
	"github.com/razims/hana_sql_exporter/internal/config"
)

type webOptions struct {
	listenAddresses []string
	webConfigFile   string
	telemetryPath   string
	timeout         time.Duration
	maxConcurrency  int
	maxRows         int
	maxScrapes      int
}

func newWebCmd(o *rootOptions) *cobra.Command {
	w := &webOptions{}
	cmd := &cobra.Command{
		Use:   "web",
		Short: "Run the exporter",
		Example: `  hana_sql_exporter web --config hana_sql_exporter.toml
  hana_sql_exporter web --web.config.file web-config.yml --timeout 15s`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runWeb(cmd.Context(), o, w)
		},
	}
	f := cmd.Flags()
	f.StringSliceVar(&w.listenAddresses, "web.listen-address", []string{":9658"}, "addresses to listen on (repeatable)")
	f.StringVar(&w.webConfigFile, "web.config.file", "", "exporter-toolkit web config file enabling TLS and/or basic auth")
	f.StringVar(&w.telemetryPath, "web.telemetry-path", "/metrics", "path under which metrics are exposed")
	f.IntVar(&w.maxScrapes, "web.max-requests", collector.DefaultMaxScrapes, "maximum concurrent scrapes; excess requests get HTTP 503")
	f.DurationVarP(&w.timeout, "timeout", "t", collector.DefaultTimeout, "maximum duration of a scrape (a shorter Prometheus scrape timeout wins)")
	f.IntVar(&w.maxConcurrency, "query.max-concurrency", collector.DefaultMaxConcurrency, "maximum concurrent queries per tenant")
	f.IntVar(&w.maxRows, "query.max-rows", collector.DefaultMaxRows, "maximum rows per query and tenant; larger results fail")
	return cmd
}

func (w *webOptions) validate() error {
	var errs []error
	if w.timeout <= 0 {
		errs = append(errs, errors.New("--timeout must be positive"))
	}
	if w.maxConcurrency <= 0 || w.maxRows <= 0 || w.maxScrapes <= 0 {
		errs = append(errs, errors.New("--query.max-concurrency, --query.max-rows and --web.max-requests must be positive"))
	}
	if len(w.telemetryPath) == 0 || w.telemetryPath[0] != '/' || w.telemetryPath == "/" || w.telemetryPath == "/healthz" {
		errs = append(errs, fmt.Errorf("--web.telemetry-path %q must start with / and not be / or /healthz", w.telemetryPath))
	}
	return errors.Join(errs...)
}

func runWeb(ctx context.Context, o *rootOptions, w *webOptions) error {
	if err := w.validate(); err != nil {
		return err
	}
	cfg, err := config.Load(o.configFile)
	if err != nil {
		return err
	}
	exp, err := collector.New(cfg, collector.Options{
		Timeout:        w.timeout,
		MaxConcurrency: w.maxConcurrency,
		MaxRows:        w.maxRows,
		MaxScrapes:     w.maxScrapes,
		Logger:         o.logger,
	})
	if err != nil {
		return err
	}
	defer func() {
		if err := exp.Close(); err != nil {
			o.logger.Warn("closing tenant connections", "err", err)
		}
	}()

	mux, err := newMux(exp, w.telemetryPath)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      w.timeout + 10*time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	o.logger.Info("starting "+exporterName, "version", version.Info(), "config", o.configFile,
		"tenants", len(cfg.Tenants), "metrics", len(cfg.Metrics))
	go exp.WarmUp(ctx)

	systemdSocket := false
	errCh := make(chan error, 1)
	go func() {
		errCh <- web.ListenAndServe(srv, &web.FlagConfig{
			WebListenAddresses: &w.listenAddresses,
			WebSystemdSocket:   &systemdSocket,
			WebConfigFile:      &w.webConfigFile,
		}, o.logger)
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		stop() // a second signal now terminates immediately
		o.logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), w.timeout+5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	}
}

// newMux serves metrics, a liveness endpoint and a landing page; every other
// path is 404.
func newMux(metrics http.Handler, telemetryPath string) (*http.ServeMux, error) {
	landing, err := web.NewLandingPage(web.LandingConfig{
		Name:        "HANA SQL Exporter",
		Description: "Prometheus exporter for SAP HANA, driven by configurable SQL queries",
		Version:     version.Info(),
		Links: []web.LandingLinks{
			{Address: telemetryPath, Text: "Metrics"},
			{Address: "/healthz", Text: "Health"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("landing page: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle(telemetryPath, metrics)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.Handle("/", landing)
	return mux, nil
}
