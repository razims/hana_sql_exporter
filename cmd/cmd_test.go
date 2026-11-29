package cmd

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testConfig = `
[[tenants]]
  name = "d01"
  connstr = "127.0.0.1:1"
  user = "monitor"
  password_env = "HANA_SQL_EXPORTER_TEST_UNSET_PASSWORD"

[[metrics]]
  name = "hdb_table_locks"
  help = "Hana table locks."
  metrictype = "gauge"
  sql = "select count(*) from <SCHEMA>.m_table_locks"
`

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hana_sql_exporter.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func TestCheckValidConfig(t *testing.T) {
	out, err := run(t, "check", "--config", writeConfig(t, testConfig))
	if err != nil {
		t.Fatalf("check error = %v, output:\n%s", err, out)
	}
	if !strings.Contains(out, "is valid: 1 tenants, 1 metrics") {
		t.Errorf("output = %q", out)
	}
}

func TestCheckInvalidConfig(t *testing.T) {
	bad := strings.Replace(testConfig, `metrictype = "gauge"`, `metrictype = "guage"`, 1) //nolint:misspell // intentional typo
	out, err := run(t, "check", "--config", writeConfig(t, bad))
	if err == nil || !strings.Contains(out, "metrictype") {
		t.Fatalf("check error = %v, output:\n%s", err, out)
	}
}

func TestCheckConnectReportsDownTenant(t *testing.T) {
	out, err := run(t, "check", "--connect", "--timeout", "5s", "--log.level", "error", "--config", writeConfig(t, testConfig))
	if err == nil {
		t.Fatalf("check --connect succeeded although the password is missing; output:\n%s", out)
	}
	if !strings.Contains(out, "DOWN") || !strings.Contains(out, "HANA_SQL_EXPORTER_TEST_UNSET_PASSWORD") {
		t.Errorf("output does not explain the failure:\n%s", out)
	}
}

func TestCheckRejectsNonPositiveTimeout(t *testing.T) {
	if _, err := run(t, "check", "--connect", "--timeout", "0s", "--config", writeConfig(t, testConfig)); err == nil {
		t.Fatal("check accepted --timeout 0s")
	}
}

func TestInvalidLogFlags(t *testing.T) {
	cfg := writeConfig(t, testConfig)
	if _, err := run(t, "check", "--config", cfg, "--log.level", "loud"); err == nil {
		t.Error("invalid --log.level accepted")
	}
	if _, err := run(t, "check", "--config", cfg, "--log.format", "xml"); err == nil {
		t.Error("invalid --log.format accepted")
	}
}

func TestWebOptionsValidate(t *testing.T) {
	ok := webOptions{timeout: time.Second, maxConcurrency: 1, maxRows: 1, maxScrapes: 1, telemetryPath: "/metrics"}
	if err := ok.validate(); err != nil {
		t.Fatalf("validate() = %v", err)
	}
	for name, mutate := range map[string]func(*webOptions){
		"zero timeout":       func(w *webOptions) { w.timeout = 0 },
		"zero concurrency":   func(w *webOptions) { w.maxConcurrency = 0 },
		"root telemetry":     func(w *webOptions) { w.telemetryPath = "/" },
		"relative telemetry": func(w *webOptions) { w.telemetryPath = "metrics" },
		"healthz telemetry":  func(w *webOptions) { w.telemetryPath = "/healthz" },
	} {
		w := ok
		mutate(&w)
		if err := w.validate(); err == nil {
			t.Errorf("%s: validate() succeeded", name)
		}
	}
}

func TestMux(t *testing.T) {
	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "metrics") })
	mux, err := newMux(metrics, "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		path string
		code int
		body string
	}{
		{"/metrics", http.StatusOK, "metrics"},
		{"/healthz", http.StatusOK, "ok"},
		{"/", http.StatusOK, "HANA SQL Exporter"},
		{"/favicon.ico", http.StatusNotFound, ""},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
		if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.body) {
			t.Errorf("GET %s = %d %q, want %d containing %q", tt.path, rec.Code, rec.Body.String(), tt.code, tt.body)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestRunWebShutsDownGracefully(t *testing.T) {
	o := &rootOptions{
		configFile: writeConfig(t, testConfig),
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	addr := freeAddr(t)
	w := &webOptions{
		listenAddresses: []string{addr},
		telemetryPath:   "/metrics",
		timeout:         time.Second,
		maxConcurrency:  1,
		maxRows:         10,
		maxScrapes:      1,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runWeb(ctx, o, w) }()

	// The server must actually serve before it is shut down.
	var served bool
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			served = resp.StatusCode == http.StatusOK && strings.Contains(string(body), `hana_sql_exporter_tenant_up{tenant="d01"} 0`)
			break
		}
	}
	if !served {
		t.Fatal("exporter did not serve /metrics before shutdown")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runWeb() = %v, want nil after shutdown", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runWeb did not shut down")
	}
}

func TestRunWebRejectsInvalidConfig(t *testing.T) {
	o := &rootOptions{configFile: writeConfig(t, "[[tenants]]\nname = 1\n"), logger: slog.Default()}
	w := &webOptions{timeout: time.Second, maxConcurrency: 1, maxRows: 1, maxScrapes: 1, telemetryPath: "/metrics"}
	if err := runWeb(context.Background(), o, w); err == nil {
		t.Fatal("runWeb() accepted an invalid config")
	}
}
