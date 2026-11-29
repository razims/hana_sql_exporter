package collector

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/razims/hana_sql_exporter/internal/config"
	"github.com/razims/hana_sql_exporter/internal/fakedb"
)

// fakeHANA answers the exporter's discovery queries like a HANA tenant and
// delegates metric queries to metric.
type fakeHANA struct {
	usage         string
	schemas       []string
	effectiveErr  error // simulates EFFECTIVE_PRIVILEGES being unusable
	grantedErr    error // simulates GRANTED_PRIVILEGES failing as well
	usageErr      error
	metric        fakedb.Handler
	metricQueries atomic.Int64
}

var (
	oneString = []fakedb.Column{{Name: "C", ScanType: fakedb.String}}
)

func (f *fakeHANA) handle(query string, args []driver.NamedValue) fakedb.Result {
	switch query {
	case usageQuery:
		if f.usageErr != nil {
			return fakedb.Result{Err: f.usageErr}
		}
		return fakedb.Result{Columns: oneString, Rows: [][]driver.Value{{f.usage}}}
	case currentUserQuery:
		return fakedb.Result{Columns: oneString, Rows: [][]driver.Value{{"MONITOR"}}}
	case effectiveSchemasQuery, grantedSchemasQuery:
		if query == effectiveSchemasQuery && f.effectiveErr != nil {
			return fakedb.Result{Err: f.effectiveErr}
		}
		if query == grantedSchemasQuery && f.grantedErr != nil {
			return fakedb.Result{Err: f.grantedErr}
		}
		res := fakedb.Result{Columns: oneString}
		for _, s := range f.schemas {
			res.Rows = append(res.Rows, []driver.Value{s})
		}
		return res
	}
	f.metricQueries.Add(1)
	return f.metric(query, args)
}

func intCol(name string) fakedb.Column { return fakedb.Column{Name: name, ScanType: fakedb.Int64} }
func strCol(name string) fakedb.Column { return fakedb.Column{Name: name, ScanType: fakedb.String} }

// rows answers every metric query with the given columns and rows.
func rows(cols []fakedb.Column, rows ...[]driver.Value) fakedb.Handler {
	return fakedb.Static(fakedb.Result{Columns: cols, Rows: rows})
}

func metric(name, sql string) config.Metric {
	return config.Metric{Name: name, Help: name + " help", MetricType: "gauge", SQL: sql}
}

func tenantCfg(name string) config.Tenant {
	return config.Tenant{Name: name, ConnStr: name + ":30015", User: "monitor"}
}

type testEnv struct {
	e     *Exporter
	hanas map[string]*fakeHANA
}

// newEnv builds an exporter whose tenants are backed by the given fake HANAs.
func newEnv(t *testing.T, cfg *config.Config, hanas map[string]*fakeHANA, opts Options) *testEnv {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("invalid test config: %v", err)
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.Open == nil {
		opts.Open = func(tc *config.Tenant, _ Options) (*sql.DB, error) {
			h, ok := hanas[tc.Name]
			if !ok {
				return nil, errors.New("connection refused")
			}
			return fakedb.Open(h.handle), nil
		}
	}
	e, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return &testEnv{e: e, hanas: hanas}
}

// scrape performs one /metrics request and returns status and body.
func (env *testEnv) scrape(t *testing.T, header http.Header) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	for k, v := range header {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	env.e.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func assertContains(t *testing.T, body string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(body, l+"\n") {
			t.Errorf("metrics output is missing line %q", l)
		}
	}
}

func assertNotContains(t *testing.T, body string, substrs ...string) {
	t.Helper()
	for _, s := range substrs {
		if strings.Contains(body, s) {
			t.Errorf("metrics output unexpectedly contains %q", s)
		}
	}
}

func TestScrapeExportsMetricsAndHealth(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01"), tenantCfg("d02")},
		Metrics: []config.Metric{metric("hdb_rowstore_bytes", "select allocated_size, host, port from <SCHEMA>.m_rs_memory")},
	}
	h := rows([]fakedb.Column{intCol("ALLOCATED_SIZE"), strCol("HOST"), strCol("PORT")},
		[]driver.Value{int64(100), "hana-1", "30003"},
		[]driver.Value{int64(200), "hana-2", "30003"},
	)
	env := newEnv(t, cfg, map[string]*fakeHANA{
		"d01": {usage: "PRODUCTION", metric: h},
		"d02": {usage: "TEST", metric: h},
	}, Options{})

	code, body := env.scrape(t, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	assertContains(t, body,
		`# TYPE hdb_rowstore_bytes gauge`,
		`hdb_rowstore_bytes{host="hana-1",port="30003",tenant="d01",usage="PRODUCTION"} 100`,
		`hdb_rowstore_bytes{host="hana-2",port="30003",tenant="d01",usage="PRODUCTION"} 200`,
		`hdb_rowstore_bytes{host="hana-1",port="30003",tenant="d02",usage="TEST"} 100`,
		`hana_sql_exporter_tenant_up{tenant="d01"} 1`,
		`hana_sql_exporter_tenant_up{tenant="d02"} 1`,
		`hana_sql_exporter_query_success{metric="hdb_rowstore_bytes",tenant="d01"} 1`,
	)
	for _, s := range []string{
		`hana_sql_exporter_query_duration_seconds{metric="hdb_rowstore_bytes",tenant="d01"}`,
		`hana_sql_exporter_query_last_success_timestamp_seconds{metric="hdb_rowstore_bytes",tenant="d01"}`,
		`hana_sql_exporter_scrape_duration_seconds`,
		`hana_sql_exporter_build_info`,
		`go_goroutines`,
	} {
		if !strings.Contains(body, s) {
			t.Errorf("metrics output is missing %q", s)
		}
	}
}

// Finding: a duplicate label set used to fail the whole /metrics request
// with HTTP 500. Now only the offending query fails.
func TestDuplicateRowsFailOnlyThatQuery(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{
			metric("hdb_dup", "select v, port from dummy"),
			metric("hdb_ok", "select 1 from dummy"),
		},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {usage: "TEST", metric: func(q string, _ []driver.NamedValue) fakedb.Result {
		if strings.Contains(q, "port") {
			return fakedb.Result{Columns: []fakedb.Column{intCol("V"), strCol("PORT")},
				Rows: [][]driver.Value{{int64(1), "30003"}, {int64(2), "30003"}}}
		}
		return fakedb.Result{Columns: []fakedb.Column{intCol("V")}, Rows: [][]driver.Value{{int64(1)}}}
	}}}, Options{})

	code, body := env.scrape(t, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	assertContains(t, body,
		`hana_sql_exporter_query_success{metric="hdb_dup",tenant="d01"} 0`,
		`hana_sql_exporter_query_errors_total{metric="hdb_dup",reason="duplicate",tenant="d01"} 1`,
		`hdb_ok{tenant="d01",usage="TEST"} 1`,
	)
	assertNotContains(t, body, `hdb_dup{`)
}

// Finding: a column named like a built-in label used to panic and kill the
// exporter.
func TestReservedLabelColumnDoesNotPanic(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_x", "select v, tenant from dummy")},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {metric: rows(
		[]fakedb.Column{intCol("V"), strCol("TENANT")}, []driver.Value{int64(1), "x"})}}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body, `hana_sql_exporter_query_errors_total{metric="hdb_x",reason="labels",tenant="d01"} 1`)
}

// Findings: DECIMAL values were dropped (scan into RawBytes failed) and one
// NULL dropped the whole result silently.
func TestDecimalAndNullValues(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_orders_value", "select sum(netwr), waerk from vbak group by waerk")},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {usage: "TEST", metric: rows(
		[]fakedb.Column{{Name: "SUM", DBType: "DECIMAL"}, strCol("WAERK")},
		[]driver.Value{fakeDecimal{coef: 12345, exp: -2}, "EUR"},
		[]driver.Value{nil, "USD"},                // NULL value: row skipped
		[]driver.Value{fakeDecimal{coef: 7}, nil}, // NULL label: empty value
	)}}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body,
		`hdb_orders_value{tenant="d01",usage="TEST",waerk="EUR"} 123.45`,
		// An empty label value is equivalent to an absent label in Prometheus.
		`hdb_orders_value{tenant="d01",usage="TEST",waerk=""} 7`,
		`hana_sql_exporter_query_success{metric="hdb_orders_value",tenant="d01"} 1`,
	)
	assertNotContains(t, body, `waerk="USD"`)
}

func TestNonNumericValueFails(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_x", "select version from m_database")},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {metric: rows(
		[]fakedb.Column{strCol("VERSION")}, []driver.Value{"2.00.059"})}}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body, `hana_sql_exporter_query_errors_total{metric="hdb_x",reason="value",tenant="d01"} 1`)
}

func TestRowLimit(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_big", "select v, id from t")},
	}
	var rs [][]driver.Value
	for i := range 6 {
		rs = append(rs, []driver.Value{int64(i), string(rune('a' + i))})
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {metric: fakedb.Static(fakedb.Result{
		Columns: []fakedb.Column{intCol("V"), strCol("ID")}, Rows: rs})}}, Options{MaxRows: 5})

	_, body := env.scrape(t, nil)
	assertContains(t, body, `hana_sql_exporter_query_errors_total{metric="hdb_big",reason="row_limit",tenant="d01"} 1`)
	assertNotContains(t, body, `hdb_big{`)
}

// Finding: a tenant that was down at startup was never monitored again.
func TestTenantDownIsReportedAndRecovers(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01"), tenantCfg("d02")},
		Metrics: []config.Metric{metric("hdb_one", "select 1 from dummy")},
	}
	one := rows([]fakedb.Column{intCol("V")}, []driver.Value{int64(1)})
	var d02Up atomic.Bool
	env := newEnv(t, cfg, nil, Options{Open: func(tc *config.Tenant, _ Options) (*sql.DB, error) {
		h := &fakeHANA{usage: "TEST", metric: one}
		if tc.Name == "d02" {
			return fakedb.OpenWithPing(h.handle, func() error {
				if !d02Up.Load() {
					return errors.New("connection refused")
				}
				return nil
			}), nil
		}
		return fakedb.Open(h.handle), nil
	}})

	_, body := env.scrape(t, nil)
	assertContains(t, body,
		`hana_sql_exporter_tenant_up{tenant="d01"} 1`,
		`hana_sql_exporter_tenant_up{tenant="d02"} 0`,
		`hdb_one{tenant="d01",usage="TEST"} 1`,
	)
	assertNotContains(t, body, `tenant="d02",usage`)

	d02Up.Store(true)
	_, body = env.scrape(t, nil)
	assertContains(t, body,
		`hana_sql_exporter_tenant_up{tenant="d02"} 1`,
		`hdb_one{tenant="d02",usage="TEST"} 1`,
	)
}

func TestOpenErrorMarksTenantDownAndRetries(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_one", "select 1 from dummy")},
	}
	var opens atomic.Int64
	env := newEnv(t, cfg, nil, Options{Open: func(*config.Tenant, Options) (*sql.DB, error) {
		opens.Add(1)
		return nil, errors.New("password environment variable is not set")
	}})

	env.scrape(t, nil)
	_, body := env.scrape(t, nil)
	assertContains(t, body, `hana_sql_exporter_tenant_up{tenant="d01"} 0`)
	if opens.Load() != 2 {
		t.Errorf("open attempts = %d, want one per scrape", opens.Load())
	}
}

func TestUsageDiscoveryFailureMarksTenantDown(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_one", "select 1 from dummy")},
	}
	h := &fakeHANA{usageErr: errors.New("insufficient privilege"), metric: rows([]fakedb.Column{intCol("V")})}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": h}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body, `hana_sql_exporter_tenant_up{tenant="d01"} 0`)
	if h.metricQueries.Load() != 0 {
		t.Error("metric queries ran against a tenant that is down")
	}
}

// Finding: "sys" was appended to every schema filter, so metrics for
// application schemas ran against SYS on tenants lacking the schema.
func TestSchemaFilter(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("abap"), tenantCfg("plain")},
		Metrics: []config.Metric{{
			Name: "hdb_jobs", Help: "h", MetricType: "gauge",
			SchemaFilter: []string{"sapabap1"},
			SQL:          "select count(*) from <SCHEMA>.tbtco",
		}},
	}
	var mu sync.Mutex
	var queries []string
	record := func(q string, _ []driver.NamedValue) fakedb.Result {
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()
		return fakedb.Result{Columns: []fakedb.Column{intCol("C")}, Rows: [][]driver.Value{{int64(3)}}}
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{
		"abap":  {usage: "TEST", schemas: []string{"SAPABAP1"}, metric: record},
		"plain": {usage: "TEST", metric: record},
	}, Options{})

	_, body := env.scrape(t, nil)
	if len(queries) != 1 || queries[0] != `select count(*) from "SAPABAP1".tbtco` {
		t.Fatalf("executed queries = %q, want only the abap tenant with the quoted catalog schema", queries)
	}
	assertContains(t, body, `hdb_jobs{tenant="abap",usage="TEST"} 3`)
	assertNotContains(t, body, `metric="hdb_jobs",tenant="plain"`)
}

func TestSchemaDiscoveryFallsBackToGrantedPrivileges(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{{Name: "hdb_x", Help: "h", MetricType: "gauge",
			SchemaFilter: []string{"SAPABAP1"}, SQL: "select 1 from <SCHEMA>.t"}},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {
		usage: "TEST", schemas: []string{"SAPABAP1"}, effectiveErr: errors.New("invalid table name"),
		metric: rows([]fakedb.Column{intCol("V")}, []driver.Value{int64(1)}),
	}}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body, `hdb_x{tenant="d01",usage="TEST"} 1`)
}

func TestExplicitSchemasSkipDiscovery(t *testing.T) {
	tc := tenantCfg("d01")
	tc.Schemas = []string{"SAPHANADB"}
	cfg := &config.Config{
		Tenants: []config.Tenant{tc},
		Metrics: []config.Metric{{Name: "hdb_x", Help: "h", MetricType: "gauge",
			SchemaFilter: []string{"saphanadb"}, SQL: "select 1 from <SCHEMA>.t"}},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {
		usage: "TEST", effectiveErr: errors.New("must not be queried"),
		metric: rows([]fakedb.Column{intCol("V")}, []driver.Value{int64(1)}),
	}}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body, `hdb_x{tenant="d01",usage="TEST"} 1`)
}

// Finding: on timeout the exporter stopped waiting but queries kept running.
// Queries now run under the scrape context and are reported as timeouts.
func TestScrapeTimeoutCancelsQueries(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_slow", "select 1 from dummy")},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {usage: "TEST", metric: fakedb.Static(fakedb.Result{
		Columns: []fakedb.Column{intCol("V")}, Rows: [][]driver.Value{{int64(1)}}, Delay: 10 * time.Second,
	})}}, Options{Timeout: 200 * time.Millisecond})

	start := time.Now()
	_, body := env.scrape(t, nil)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("scrape took %v, want it bounded by the timeout", d)
	}
	assertContains(t, body, `hana_sql_exporter_query_errors_total{metric="hdb_slow",reason="timeout",tenant="d01"} 1`)
}

func TestScrapeTimeoutHeader(t *testing.T) {
	e := &Exporter{opts: Options{Timeout: 10 * time.Second}}
	tests := map[string]time.Duration{
		"":     10 * time.Second,
		"5":    4500 * time.Millisecond,
		"30":   10 * time.Second, // flag is the upper bound
		"0.2":  10 * time.Second, // too small to leave a margin: ignored
		"junk": 10 * time.Second,
	}
	for header, want := range tests {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if header != "" {
			req.Header.Set("X-Prometheus-Scrape-Timeout-Seconds", header)
		}
		if got := e.scrapeTimeout(req); got != want {
			t.Errorf("scrapeTimeout(%q) = %v, want %v", header, got, want)
		}
	}
}

// Finding: every scrape started metrics x tenants goroutines with up to 25
// connections per tenant. Queries per tenant are now bounded.
func TestQueryConcurrencyPerTenantIsBounded(t *testing.T) {
	var ms []config.Metric
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		ms = append(ms, metric("hdb_"+n, "select 1 from dummy -- "+n))
	}
	cfg := &config.Config{Tenants: []config.Tenant{tenantCfg("d01")}, Metrics: ms}

	var inFlight, peak atomic.Int64
	slow := func(string, []driver.NamedValue) fakedb.Result {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		return fakedb.Result{Columns: []fakedb.Column{intCol("V")}, Rows: [][]driver.Value{{int64(1)}}}
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {metric: slow}}, Options{MaxConcurrency: 2})

	var wg sync.WaitGroup
	for range 3 { // overlapping scrapes share the per-tenant bound
		wg.Go(func() { env.scrape(t, nil) })
	}
	wg.Wait()
	if p := peak.Load(); p > 2 {
		t.Errorf("peak concurrent queries = %d, want <= 2", p)
	}
}

func TestTooManyConcurrentScrapes(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_slow", "select 1 from dummy")},
	}
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {metric: func(string, []driver.NamedValue) fakedb.Result {
		started <- struct{}{}
		<-release
		return fakedb.Result{Columns: []fakedb.Column{intCol("V")}, Rows: [][]driver.Value{{int64(1)}}}
	}}}, Options{MaxScrapes: 1})

	done := make(chan struct{})
	go func() { env.scrape(t, nil); close(done) }()
	<-started
	code, _ := env.scrape(t, nil)
	close(release)
	<-done
	if code != http.StatusServiceUnavailable {
		t.Errorf("second concurrent scrape status = %d, want 503", code)
	}
}

func TestQueryErrorIsIsolated(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_bad", "select broken"), metric("hdb_good", "select 1 from dummy")},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {usage: "TEST", metric: func(q string, _ []driver.NamedValue) fakedb.Result {
		if strings.Contains(q, "broken") {
			return fakedb.Result{Err: errors.New("sql syntax error")}
		}
		return fakedb.Result{Columns: []fakedb.Column{intCol("V")}, Rows: [][]driver.Value{{int64(5)}}}
	}}}, Options{})

	env.scrape(t, nil)
	code, body := env.scrape(t, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	assertContains(t, body,
		`hdb_good{tenant="d01",usage="TEST"} 5`,
		`hana_sql_exporter_query_success{metric="hdb_bad",tenant="d01"} 0`,
		`hana_sql_exporter_query_errors_total{metric="hdb_bad",reason="query",tenant="d01"} 2`,
	)
	assertNotContains(t, body, `query_last_success_timestamp_seconds{metric="hdb_bad"`)
}

func TestCounterType(t *testing.T) {
	m := metric("hdb_events_total", "select 1 from dummy")
	m.MetricType = "Counter"
	cfg := &config.Config{Tenants: []config.Tenant{tenantCfg("d01")}, Metrics: []config.Metric{m}}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {usage: "TEST", metric: rows(
		[]fakedb.Column{intCol("V")}, []driver.Value{int64(9)})}}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body, `# TYPE hdb_events_total counter`, `hdb_events_total{tenant="d01",usage="TEST"} 9`)
}

func TestProbeDoesNotTouchMetrics(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_bad", "select broken")},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": {metric: fakedb.Static(fakedb.Result{Err: errors.New("boom")})}}, Options{})

	rep := env.e.Probe(context.Background())
	if len(rep.Tenants) != 1 || !rep.Tenants[0].Up {
		t.Fatalf("tenants = %+v", rep.Tenants)
	}
	if len(rep.Queries) != 1 || rep.Queries[0].Reason != ReasonQuery {
		t.Fatalf("queries = %+v", rep.Queries)
	}
	_, body := env.scrape(t, nil)
	assertContains(t, body, `hana_sql_exporter_query_errors_total{metric="hdb_bad",reason="query",tenant="d01"} 1`)
}

// Review finding: a failed schema discovery was cached for the discovery
// interval and silently skipped every metric with a schemafilter. It is now
// reported as a failed query and retried on the next scrape.
func TestSchemaDiscoveryFailureIsReportedAndRetried(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{
			{Name: "hdb_jobs", Help: "h", MetricType: "gauge", SchemaFilter: []string{"SAPABAP1"}, SQL: "select 1 from <SCHEMA>.tbtco"},
			metric("hdb_sys", "select 1 from <SCHEMA>.m_table_locks"),
		},
	}
	h := &fakeHANA{
		usage: "TEST", schemas: []string{"SAPABAP1"},
		effectiveErr: errors.New("timeout"), grantedErr: errors.New("timeout"),
		metric: rows([]fakedb.Column{intCol("V")}, []driver.Value{int64(1)}),
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{"d01": h}, Options{})

	_, body := env.scrape(t, nil)
	assertContains(t, body,
		`hana_sql_exporter_tenant_up{tenant="d01"} 1`,
		`hdb_sys{tenant="d01",usage="TEST"} 1`,
		`hana_sql_exporter_query_success{metric="hdb_jobs",tenant="d01"} 0`,
		`hana_sql_exporter_query_errors_total{metric="hdb_jobs",reason="schema",tenant="d01"} 1`,
	)

	h.effectiveErr, h.grantedErr = nil, nil // HANA recovers; no 10-minute wait
	_, body = env.scrape(t, nil)
	assertContains(t, body, `hdb_jobs{tenant="d01",usage="TEST"} 1`)
}

// Review finding: check --connect did not run the cross-tenant label check,
// so it could pass while a scrape fails.
func TestProbeReportsDivergingLabelNames(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01"), tenantCfg("d02")},
		Metrics: []config.Metric{metric("hdb_x", "select v, port from t")},
	}
	env := newEnv(t, cfg, map[string]*fakeHANA{
		"d01": {metric: rows([]fakedb.Column{intCol("V"), strCol("PORT")}, []driver.Value{int64(1), "1"})},
		"d02": {metric: rows([]fakedb.Column{intCol("V"), strCol("HOST")}, []driver.Value{int64(1), "h"})},
	}, Options{})

	rep := env.e.Probe(context.Background())
	var failed int
	for _, q := range rep.Queries {
		if q.Err != nil && q.Reason == ReasonLabels {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("queries failing with reason labels = %d, want 1; report: %+v", failed, rep.Queries)
	}
}

// Review finding: a scrape waiting for another scrape's connect ignored its
// own deadline.
func TestWaitingForConnectHonoursContext(t *testing.T) {
	release := make(chan struct{})
	opts := Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Open: func(*config.Tenant, Options) (*sql.DB, error) {
		h := &fakeHANA{usage: "TEST"}
		return fakedb.OpenWithPing(h.handle, func() error { <-release; return nil }), nil
	}}
	opts.setDefaults()
	tn := newTenant(&config.Tenant{Name: "d01"}, opts)
	t.Cleanup(func() { _ = tn.close() })

	first := make(chan struct{})
	go func() { _, _, _ = tn.ready(context.Background()); close(first) }() // blocks in ping
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := tn.ready(ctx)
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("second ready() = %v after %v, want a context error near the deadline", err, time.Since(start))
	}
	close(release)
	<-first
}

func TestClosedExporterDoesNotReconnect(t *testing.T) {
	cfg := &config.Config{
		Tenants: []config.Tenant{tenantCfg("d01")},
		Metrics: []config.Metric{metric("hdb_one", "select 1 from dummy")},
	}
	var opens atomic.Int64
	env := newEnv(t, cfg, nil, Options{Open: func(*config.Tenant, Options) (*sql.DB, error) {
		opens.Add(1)
		h := &fakeHANA{usage: "TEST", metric: rows([]fakedb.Column{intCol("V")}, []driver.Value{int64(1)})}
		return fakedb.Open(h.handle), nil
	}})
	if err := env.e.Close(); err != nil {
		t.Fatal(err)
	}
	rep := env.e.Probe(context.Background()) // e.g. a WarmUp still running at shutdown
	if rep.Tenants[0].Up || !errors.Is(rep.Tenants[0].Err, errClosed) || opens.Load() != 0 {
		t.Fatalf("after Close: tenant %+v, opens %d; want down with errClosed and no reconnect", rep.Tenants[0], opens.Load())
	}
}
