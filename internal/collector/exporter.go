// Package collector runs the configured SQL queries against HANA tenants and
// exposes the results, plus the exporter's own health metrics, to Prometheus.
//
// Every scrape gets its own registry bound to the request context, so a
// scrape deadline or a disconnecting client cancels the running queries.
// Database load is bounded per tenant, failures are reported per tenant and
// query instead of failing the whole scrape, and nothing in the collection
// path panics on bad data.
package collector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/razims/hana_sql_exporter/internal/config"
)

// Options tune the exporter. Zero values are replaced by defaults.
type Options struct {
	// Timeout bounds one scrape. A shorter Prometheus scrape timeout
	// (X-Prometheus-Scrape-Timeout-Seconds) takes precedence.
	Timeout time.Duration
	// MaxConcurrency bounds concurrent queries per tenant, across scrapes.
	MaxConcurrency int
	// MaxRows bounds the rows of one query on one tenant. A query returning
	// more rows fails instead of creating unbounded series.
	MaxRows int
	// MaxScrapes bounds concurrent scrapes; excess requests get HTTP 503.
	MaxScrapes int
	// DiscoveryInterval is how often tenant usage and schemas are re-read.
	DiscoveryInterval time.Duration
	Logger            *slog.Logger
	// Open opens a tenant connection pool. Defaults to OpenHDB.
	Open OpenFunc
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

// Defaults for Options.
const (
	DefaultTimeout           = 10 * time.Second
	DefaultMaxConcurrency    = 4
	DefaultMaxRows           = 1000
	DefaultMaxScrapes        = 4
	DefaultDiscoveryInterval = 10 * time.Minute
)

func (o *Options) setDefaults() {
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.MaxConcurrency <= 0 {
		o.MaxConcurrency = DefaultMaxConcurrency
	}
	if o.MaxRows <= 0 {
		o.MaxRows = DefaultMaxRows
	}
	if o.MaxScrapes <= 0 {
		o.MaxScrapes = DefaultMaxScrapes
	}
	if o.DiscoveryInterval <= 0 {
		o.DiscoveryInterval = DefaultDiscoveryInterval
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Open == nil {
		o.Open = OpenHDB
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

func (o Options) now() time.Time { return o.Now() }

// Failure reasons, used as the "reason" label of the error counter.
const (
	ReasonTimeout   = "timeout"
	ReasonQuery     = "query"
	ReasonScan      = "scan"
	ReasonValue     = "value"
	ReasonLabels    = "labels"
	ReasonDuplicate = "duplicate"
	ReasonRowLimit  = "row_limit"
	ReasonSchema    = "schema"
)

var (
	tenantUpDesc = prometheus.NewDesc(config.SelfMetricPrefix+"tenant_up",
		"Whether the tenant was reachable (1) or not (0) during this scrape.",
		[]string{"tenant"}, nil)
	querySuccessDesc = prometheus.NewDesc(config.SelfMetricPrefix+"query_success",
		"Whether the metric query succeeded (1) or failed (0) on the tenant during this scrape.",
		[]string{"metric", "tenant"}, nil)
	queryDurationDesc = prometheus.NewDesc(config.SelfMetricPrefix+"query_duration_seconds",
		"Duration of the metric query on the tenant during this scrape.",
		[]string{"metric", "tenant"}, nil)
	queryLastSuccessDesc = prometheus.NewDesc(config.SelfMetricPrefix+"query_last_success_timestamp_seconds",
		"Unix time of the last successful metric query on the tenant.",
		[]string{"metric", "tenant"}, nil)
	scrapeDurationDesc = prometheus.NewDesc(config.SelfMetricPrefix+"scrape_duration_seconds",
		"Duration of the scrape.", nil, nil)
)

// Exporter collects the configured metrics from all tenants.
type Exporter struct {
	metrics      []*config.Metric
	metricByName map[string]*config.Metric
	tenants      []*tenant
	opts         Options
	logger       *slog.Logger
	scrapes      chan struct{}

	static      *prometheus.Registry
	queryErrors *prometheus.CounterVec

	mu          sync.Mutex
	lastSuccess map[[2]string]time.Time // {metric, tenant}
}

// New creates an exporter for a validated configuration. It does not
// connect; tenants are connected lazily (see WarmUp).
func New(cfg *config.Config, opts Options) (*Exporter, error) {
	opts.setDefaults()
	e := &Exporter{
		metricByName: map[string]*config.Metric{},
		opts:         opts,
		logger:       opts.Logger,
		scrapes:      make(chan struct{}, opts.MaxScrapes),
		static:       prometheus.NewRegistry(),
		lastSuccess:  map[[2]string]time.Time{},
		queryErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: config.SelfMetricPrefix + "query_errors_total",
			Help: "Failed metric queries by tenant and reason.",
		}, []string{"metric", "tenant", "reason"}),
	}
	for i := range cfg.Metrics {
		m := &cfg.Metrics[i]
		e.metrics = append(e.metrics, m)
		e.metricByName[m.Name] = m
	}
	for i := range cfg.Tenants {
		e.tenants = append(e.tenants, newTenant(&cfg.Tenants[i], opts))
	}
	for _, c := range []prometheus.Collector{
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		versioncollector.NewCollector("hana_sql_exporter"),
		e.queryErrors,
	} {
		if err := e.static.Register(c); err != nil {
			return nil, fmt.Errorf("register collector: %w", err)
		}
	}
	return e, nil
}

// TenantStatus is the reachability of one tenant.
type TenantStatus struct {
	Name string
	Up   bool
	Err  error
}

// Sample is one result row.
type Sample struct {
	Value       float64
	LabelValues []string
}

// QueryResult is the outcome of one metric query on one tenant.
type QueryResult struct {
	Metric     string
	Tenant     string
	Schema     string
	LabelNames []string
	Samples    []Sample
	NullRows   int // rows skipped because the value was NULL
	Duration   time.Duration
	Reason     string // set when Err is set
	Err        error

	metrics []prometheus.Metric // built from Samples by buildMetrics
}

func (r *QueryResult) fail(reason string, err error) {
	r.Reason, r.Err, r.Samples, r.metrics = reason, err, nil, nil
}

// Report is the outcome of one collection.
type Report struct {
	Tenants []TenantStatus
	Queries []QueryResult
}

// Probe connects to every tenant and runs every eligible query once,
// without touching the exporter's metrics. Used by the check command.
func (e *Exporter) Probe(ctx context.Context) Report {
	return e.collect(ctx)
}

// WarmUp connects all tenants in the background so the first scrape is fast.
func (e *Exporter) WarmUp(ctx context.Context) {
	var wg sync.WaitGroup
	for _, t := range e.tenants {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, e.opts.Timeout)
			defer cancel()
			if _, info, err := t.ready(ctx); err != nil {
				t.logger.Warn("tenant not reachable; will retry on every scrape", "err", err)
			} else {
				t.logger.Info("tenant connected", "usage", info.usage, "schemas", info.schemas)
			}
		})
	}
	wg.Wait()
}

// Close closes all tenant connection pools.
func (e *Exporter) Close() error {
	var errs []error
	for _, t := range e.tenants {
		errs = append(errs, t.close())
	}
	return errors.Join(errs...)
}

type job struct {
	metric *config.Metric
	schema string
}

func (e *Exporter) collect(ctx context.Context) Report {
	rep := Report{Tenants: make([]TenantStatus, len(e.tenants))}
	perTenant := make([][]QueryResult, len(e.tenants))

	var wg sync.WaitGroup
	for i, t := range e.tenants {
		wg.Go(func() {
			db, info, err := t.ready(ctx)
			rep.Tenants[i] = TenantStatus{Name: t.cfg.Name, Up: err == nil, Err: err}
			if err != nil {
				return
			}

			// Filter before scheduling: only eligible queries cost anything.
			var jobs []job
			var failed []QueryResult
			for _, m := range e.metrics {
				if !m.AppliesTo(t.cfg) {
					continue
				}
				schema, ok := resolveSchema(m.SchemaFilter, info.schemas)
				if !ok && info.schemaErr != nil {
					// Not a filter decision: the schemas are unknown.
					skipped := QueryResult{Metric: m.Name, Tenant: t.cfg.Name}
					skipped.fail(ReasonSchema, info.schemaErr)
					failed = append(failed, skipped)
					continue
				}
				if !ok {
					t.logger.Debug("skipping metric: tenant cannot read any schema of its schemafilter",
						"metric", m.Name, "schemafilter", m.SchemaFilter)
					continue
				}
				jobs = append(jobs, job{metric: m, schema: schema})
			}

			results := make([]QueryResult, len(jobs), len(jobs)+len(failed))
			next := make(chan int, len(jobs))
			for j := range jobs {
				next <- j
			}
			close(next)
			var workers sync.WaitGroup
			for range min(e.opts.MaxConcurrency, len(jobs)) {
				workers.Go(func() {
					for j := range next {
						results[j] = e.runQuery(ctx, t, db, info, jobs[j])
					}
				})
			}
			workers.Wait()
			perTenant[i] = append(results, failed...)
		})
	}
	wg.Wait()

	for _, results := range perTenant {
		rep.Queries = append(rep.Queries, results...)
	}
	e.buildMetrics(&rep)
	return rep
}

// buildMetrics turns the samples of successful queries into Prometheus
// metrics. Problems that only show up across tenants (diverging label names)
// or in metric construction fail the affected query. Running this during
// collection lets Probe (the check command) report exactly what a scrape
// would export.
func (e *Exporter) buildMetrics(rep *Report) {
	familyLabels := map[string][]string{}
	for i := range rep.Queries {
		q := &rep.Queries[i]
		if q.Err != nil {
			continue
		}
		m := e.metricByName[q.Metric]
		if prev, ok := familyLabels[q.Metric]; ok && !slices.Equal(prev, q.LabelNames) {
			q.fail(ReasonLabels, fmt.Errorf("label names %v differ from %v returned by another tenant", q.LabelNames, prev))
			continue
		}
		valueType := prometheus.GaugeValue
		if m.IsCounter() {
			valueType = prometheus.CounterValue
		}
		desc := prometheus.NewDesc(m.Name, m.Help, q.LabelNames, nil)
		metrics := make([]prometheus.Metric, 0, len(q.Samples))
		var err error
		for _, s := range q.Samples {
			var pm prometheus.Metric
			if pm, err = prometheus.NewConstMetric(desc, valueType, s.Value, s.LabelValues...); err != nil {
				break
			}
			metrics = append(metrics, pm)
		}
		if err != nil {
			q.fail(ReasonLabels, err)
			continue
		}
		familyLabels[q.Metric] = q.LabelNames
		q.metrics = metrics
	}
}

func (e *Exporter) runQuery(ctx context.Context, t *tenant, db *sql.DB, info tenantInfo, j job) (r QueryResult) {
	r = QueryResult{Metric: j.metric.Name, Tenant: t.cfg.Name, Schema: j.schema}
	start := time.Now()
	defer func() { r.Duration = time.Since(start) }()

	if err := t.acquire(ctx); err != nil {
		r.fail(ReasonTimeout, fmt.Errorf("waiting for a query slot: %w", err))
		return r
	}
	defer t.release()

	rows, err := db.QueryContext(ctx, buildSQL(j.metric.SQL, j.schema))
	if err != nil {
		r.fail(classify(ctx, ReasonQuery), err)
		return r
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		r.fail(ReasonQuery, err)
		return r
	}
	if len(cols) == 0 {
		r.fail(ReasonQuery, errors.New("query returned no columns"))
		return r
	}
	if r.LabelNames, err = labelNames(cols); err != nil {
		r.fail(ReasonLabels, err)
		return r
	}

	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	seen := map[string]bool{}
	rowCount := 0
	for rows.Next() {
		if rowCount++; rowCount > e.opts.MaxRows {
			r.fail(ReasonRowLimit, fmt.Errorf("query returned more than %d rows; aggregate the result or raise --query.max-rows", e.opts.MaxRows))
			return r
		}
		if err := rows.Scan(ptrs...); err != nil {
			r.fail(ReasonScan, err)
			return r
		}
		v, err := toFloat(vals[0])
		if errors.Is(err, errNull) {
			r.NullRows++
			continue
		}
		if err != nil {
			r.fail(ReasonValue, fmt.Errorf("column %q: %w", cols[0], err))
			return r
		}
		lv := make([]string, 0, len(r.LabelNames))
		lv = append(lv, t.cfg.Name, info.usage)
		for i, raw := range vals[1:] {
			s, err := toLabel(raw)
			if err != nil {
				r.fail(ReasonValue, fmt.Errorf("column %q: %w", cols[i+1], err))
				return r
			}
			lv = append(lv, s)
		}
		key := strings.Join(lv, "\xff")
		if seen[key] {
			r.fail(ReasonDuplicate, fmt.Errorf("several rows have the labels %v; aggregate them or add a distinguishing column (e.g. host)", lv[2:]))
			return r
		}
		seen[key] = true
		r.Samples = append(r.Samples, Sample{Value: v, LabelValues: lv})
	}
	if err := rows.Err(); err != nil {
		r.fail(classify(ctx, ReasonQuery), err)
		return r
	}
	return r
}

// classify maps an error to ReasonTimeout when the scrape context ended.
func classify(ctx context.Context, reason string) string {
	if ctx.Err() != nil {
		return ReasonTimeout
	}
	return reason
}

// ServeHTTP serves one scrape.
func (e *Exporter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case e.scrapes <- struct{}{}:
		defer func() { <-e.scrapes }()
	default:
		http.Error(w, "too many concurrent scrapes", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), e.scrapeTimeout(r))
	defer cancel()

	reg := prometheus.NewRegistry()
	if err := reg.Register(&scrape{e: e, ctx: ctx}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The scrape registry is gathered first so that error counters
	// incremented during this scrape are already included.
	promhttp.HandlerFor(prometheus.Gatherers{reg, e.static}, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
		ErrorLog:      promLogger{e.logger},
	}).ServeHTTP(w, r)
}

// scrapeTimeout honours a shorter Prometheus scrape timeout, leaving a
// margin to encode and send the response.
func (e *Exporter) scrapeTimeout(r *http.Request) time.Duration {
	timeout := e.opts.Timeout
	if v := r.Header.Get("X-Prometheus-Scrape-Timeout-Seconds"); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
			if d := time.Duration(s*float64(time.Second)) - 500*time.Millisecond; d > 0 && d < timeout {
				timeout = d
			}
		}
	}
	return timeout
}

// scrape is an unchecked collector bound to one request.
type scrape struct {
	e   *Exporter
	ctx context.Context
}

func (s *scrape) Describe(chan<- *prometheus.Desc) {}

func (s *scrape) Collect(ch chan<- prometheus.Metric) {
	start := time.Now()
	s.e.emit(ch, s.e.collect(s.ctx))
	ch <- prometheus.MustNewConstMetric(scrapeDurationDesc, prometheus.GaugeValue, time.Since(start).Seconds())
}

func (e *Exporter) emit(ch chan<- prometheus.Metric, rep Report) {
	for _, ts := range rep.Tenants {
		up := 0.0
		if ts.Up {
			up = 1
		} else {
			e.logger.Warn("tenant down", "tenant", ts.Name, "err", ts.Err)
		}
		ch <- prometheus.MustNewConstMetric(tenantUpDesc, prometheus.GaugeValue, up, ts.Name)
	}

	for i := range rep.Queries {
		q := &rep.Queries[i]
		for _, pm := range q.metrics {
			ch <- pm
		}

		success := 1.0
		if q.Err != nil {
			success = 0
			e.queryErrors.WithLabelValues(q.Metric, q.Tenant, q.Reason).Inc()
			e.logger.Warn("metric query failed", "metric", q.Metric, "tenant", q.Tenant,
				"reason", q.Reason, "err", q.Err)
		} else if q.NullRows > 0 {
			e.logger.Debug("rows with NULL value skipped", "metric", q.Metric, "tenant", q.Tenant, "rows", q.NullRows)
		}
		ch <- prometheus.MustNewConstMetric(querySuccessDesc, prometheus.GaugeValue, success, q.Metric, q.Tenant)
		ch <- prometheus.MustNewConstMetric(queryDurationDesc, prometheus.GaugeValue, q.Duration.Seconds(), q.Metric, q.Tenant)

		if last, ok := e.recordSuccess(q); ok {
			ch <- prometheus.MustNewConstMetric(queryLastSuccessDesc, prometheus.GaugeValue,
				float64(last.UnixNano())/1e9, q.Metric, q.Tenant)
		}
	}
}

// recordSuccess updates and returns the last success time of a query.
func (e *Exporter) recordSuccess(q *QueryResult) (time.Time, bool) {
	key := [2]string{q.Metric, q.Tenant}
	e.mu.Lock()
	defer e.mu.Unlock()
	if q.Err == nil {
		e.lastSuccess[key] = e.opts.now()
	}
	t, ok := e.lastSuccess[key]
	return t, ok
}

// promLogger adapts slog to promhttp's error logger.
type promLogger struct{ l *slog.Logger }

func (p promLogger) Println(v ...any) { p.l.Error(fmt.Sprint(v...)) }
