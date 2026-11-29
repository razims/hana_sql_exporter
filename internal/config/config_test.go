package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validTOML = `
[[tenants]]
  name = "d01"
  tags = ["abap"]
  connstr = "host1.example.com:31041"
  user = "monitor"

[[metrics]]
  name = "hdb_table_locks"
  help = "Hana table locks."
  metrictype = "gauge"
  sql = "select count(*) from <SCHEMA>.m_table_locks"
`

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(validTOML))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if got := cfg.Tenants[0].ConnStr; got != "host1.example.com:31041" {
		t.Errorf("connstr = %q", got)
	}
	if cfg.Metrics[0].IsCounter() {
		t.Error("gauge reported as counter")
	}
}

// Keys are matched case-insensitively, so the historic CamelCase spelling
// (ConnStr, MetricType, SQL / Sql) keeps working.
func TestParseCaseInsensitiveKeys(t *testing.T) {
	data := `
[[Tenants]]
  Name = "d01"
  ConnStr = "h:1"
  User = "u"

[[Metrics]]
  Name = "m"
  Help = "h"
  MetricType = "Counter"
  Sql = "select 1 from dummy"
`
	cfg, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if !cfg.Metrics[0].IsCounter() {
		t.Error("MetricType Counter not recognised")
	}
	if cfg.Metrics[0].SQL != "select 1 from dummy" {
		t.Errorf("SQL = %q", cfg.Metrics[0].SQL)
	}
}

func TestParseDatabaseName(t *testing.T) {
	data := strings.Replace(validTOML, `user = "monitor"`, "user = \"monitor\"\n  database_name = \"BH1\"", 1)
	cfg, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if got := cfg.Tenants[0].DatabaseName; got != "BH1" {
		t.Errorf("database_name = %q, want BH1", got)
	}
}

func TestParseRejectsUnknownKeys(t *testing.T) {
	data := validTOML + "\nsecret = [1, 2, 3]\n"
	_, err := Parse([]byte(data))
	if err == nil || !strings.Contains(err.Error(), "unknown keys") {
		t.Fatalf("Parse() error = %v, want unknown keys error", err)
	}
}

func TestValidate(t *testing.T) {
	okTenant := Tenant{Name: "d01", ConnStr: "h:1", User: "u"}
	okMetric := Metric{Name: "m", Help: "h", MetricType: "gauge", SQL: "select 1 from dummy"}

	tests := []struct {
		name    string
		mutate  func(c *Config)
		wantErr string // empty: valid
	}{
		{name: "valid", mutate: func(*Config) {}},
		{name: "no tenants", mutate: func(c *Config) { c.Tenants = nil }, wantErr: "no tenants"},
		{name: "no metrics", mutate: func(c *Config) { c.Metrics = nil }, wantErr: "no metrics"},
		{name: "tenant without name", mutate: func(c *Config) { c.Tenants[0].Name = " " }, wantErr: "name is required"},
		{name: "tenant without user", mutate: func(c *Config) { c.Tenants[0].User = "" }, wantErr: "user is required"},
		{name: "tenant without connstr", mutate: func(c *Config) { c.Tenants[0].ConnStr = "" }, wantErr: "connstr is required"},
		{name: "connstr without port", mutate: func(c *Config) { c.Tenants[0].ConnStr = "host" }, wantErr: "must be host:port"},
		{name: "connstr with credentials", mutate: func(c *Config) { c.Tenants[0].ConnStr = "u:p@host:30015" }, wantErr: "must be host:port"},
		{name: "duplicate tenant (case-insensitive)", mutate: func(c *Config) {
			c.Tenants = append(c.Tenants, Tenant{Name: "D01", ConnStr: "h:2", User: "u"})
		}, wantErr: "duplicate tenant name"},
		{name: "tenant name with spaces", mutate: func(c *Config) { c.Tenants[0].Name = " d01" }, wantErr: "leading or trailing spaces"},
		{name: "empty tag", mutate: func(c *Config) { c.Tenants[0].Tags = []string{"abap", ""} }, wantErr: "tags must not contain empty"},
		{name: "empty schema", mutate: func(c *Config) { c.Tenants[0].Schemas = []string{" "} }, wantErr: "schemas must not contain empty"},
		{name: "empty tagfilter entry", mutate: func(c *Config) { c.Metrics[0].TagFilter = []string{""} }, wantErr: "tagfilter must not contain empty"},
		{name: "empty schemafilter entry", mutate: func(c *Config) { c.Metrics[0].SchemaFilter = []string{""} }, wantErr: "schemafilter must not contain empty"},
		{name: "colliding derived password variables", mutate: func(c *Config) {
			c.Tenants = []Tenant{{Name: "d-01", ConnStr: "h:1", User: "u"}, {Name: "d_01", ConnStr: "h:2", User: "u"}}
		}, wantErr: "collides with tenant"},
		{name: "shared password via explicit password_env is allowed", mutate: func(c *Config) {
			c.Tenants = []Tenant{{Name: "d-01", ConnStr: "h:1", User: "u", PasswordEnv: "PW"}, {Name: "d_01", ConnStr: "h:2", User: "u", PasswordEnv: "PW"}}
		}},
		{name: "both password sources", mutate: func(c *Config) {
			c.Tenants[0].PasswordFile, c.Tenants[0].PasswordEnv = "/f", "E"
		}, wantErr: "mutually exclusive"},
		{name: "tls options while disabled", mutate: func(c *Config) { c.Tenants[0].TLS.CAFile = "/ca.pem" }, wantErr: "tls.enabled is false"},
		{name: "metric without name", mutate: func(c *Config) { c.Metrics[0].Name = "" }, wantErr: "name is required"},
		{name: "invalid metric name", mutate: func(c *Config) { c.Metrics[0].Name = "hdb-locks" }, wantErr: "name must match"},
		{name: "reserved metric prefix", mutate: func(c *Config) { c.Metrics[0].Name = "hana_sql_exporter_up" }, wantErr: "reserved"},
		{name: "runtime metric prefix", mutate: func(c *Config) { c.Metrics[0].Name = "go_goroutines" }, wantErr: "reserved"},
		{name: "metric without help", mutate: func(c *Config) { c.Metrics[0].Help = "" }, wantErr: "help is required"},
		{name: "unknown metric type", mutate: func(c *Config) { c.Metrics[0].MetricType = "guage" }, wantErr: "metrictype"}, //nolint:misspell // intentional typo
		{name: "histogram type", mutate: func(c *Config) { c.Metrics[0].MetricType = "histogram" }, wantErr: "metrictype"},
		{name: "empty sql", mutate: func(c *Config) { c.Metrics[0].SQL = "  " }, wantErr: "sql is required"},
		{name: "short sql", mutate: func(c *Config) { c.Metrics[0].SQL = "sel" }, wantErr: "SELECT or WITH"},
		{name: "update statement", mutate: func(c *Config) { c.Metrics[0].SQL = "update t set a = 1" }, wantErr: "SELECT or WITH"},
		{name: "duplicate metric", mutate: func(c *Config) { c.Metrics = append(c.Metrics, okMetric) }, wantErr: "duplicate metric name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Tenants: []Tenant{okTenant}, Metrics: []Metric{okMetric}}
			tt.mutate(cfg)
			err := cfg.Validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("Validate() error = %v, want nil", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("Validate() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateReportsAllErrors(t *testing.T) {
	cfg := &Config{
		Tenants: []Tenant{{Name: "d01"}},
		Metrics: []Metric{{Name: "m", MetricType: "x"}},
	}
	err := cfg.Validate()
	for _, want := range []string{"user is required", "connstr is required", "help is required", "metrictype", "sql is required"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() error = %v, missing %q", err, want)
		}
	}
}

func TestIsQuery(t *testing.T) {
	tests := map[string]bool{
		"select 1 from dummy":                    true,
		"  SELECT 1 FROM DUMMY":                  true,
		"with x as (select 1 from dummy) select": true,
		"(select 1 from dummy)":                  true,
		"-- comment\nselect 1 from dummy":        true,
		"/* c */ select 1 from dummy":            true,
		"selection":                              false,
		"update t set a = 1":                     false,
		"delete from t":                          false,
		"123":                                    false,
		"-- only a comment":                      false,
		"/* unterminated":                        false,
		"":                                       false,
	}
	for sql, want := range tests {
		if got := IsQuery(sql); got != want {
			t.Errorf("IsQuery(%q) = %v, want %v", sql, got, want)
		}
	}
}

func TestAppliesTo(t *testing.T) {
	tenant := &Tenant{Tags: []string{"ABAP", "erp"}}
	tests := []struct {
		filter []string
		want   bool
	}{
		{nil, true},
		{[]string{"abap"}, true},
		{[]string{"abap", "ERP"}, true},
		{[]string{"abap", "bw"}, false},
	}
	for _, tt := range tests {
		m := &Metric{TagFilter: tt.filter}
		if got := m.AppliesTo(tenant); got != tt.want {
			t.Errorf("AppliesTo(%v) = %v, want %v", tt.filter, got, tt.want)
		}
	}
}

func TestPasswordEnvName(t *testing.T) {
	tests := []struct {
		tenant Tenant
		want   string
	}{
		{Tenant{Name: "d01"}, "HANA_SQL_EXPORTER_PASSWORD_D01"},
		{Tenant{Name: "prod-db.1"}, "HANA_SQL_EXPORTER_PASSWORD_PROD_DB_1"},
		{Tenant{Name: "d01", PasswordEnv: "MY_PW"}, "MY_PW"},
	}
	for _, tt := range tests {
		if got := tt.tenant.PasswordEnvName(); got != tt.want {
			t.Errorf("PasswordEnvName(%+v) = %q, want %q", tt.tenant, got, tt.want)
		}
	}
}

func TestPassword(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "pw")
	if err := os.WriteFile(file, []byte("s3cr@t/#%?\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANA_SQL_EXPORTER_PASSWORD_D02", "from-default-env")
	t.Setenv("CUSTOM_PW", "from-custom-env")

	tests := []struct {
		name    string
		tenant  Tenant
		want    string
		wantErr bool
	}{
		{name: "file, trailing newline trimmed", tenant: Tenant{Name: "d01", PasswordFile: file}, want: "s3cr@t/#%?"},
		{name: "missing file", tenant: Tenant{Name: "d01", PasswordFile: filepath.Join(dir, "nope")}, wantErr: true},
		{name: "empty file", tenant: Tenant{Name: "d01", PasswordFile: empty}, wantErr: true},
		{name: "default env", tenant: Tenant{Name: "d02"}, want: "from-default-env"},
		{name: "custom env", tenant: Tenant{Name: "d03", PasswordEnv: "CUSTOM_PW"}, want: "from-custom-env"},
		{name: "unset env", tenant: Tenant{Name: "d04"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.tenant.Password()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Password() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("Password() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.toml")
	if err := os.WriteFile(path, []byte(validTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Fatal("Load() of missing file succeeded")
	}
}

// The shipped example must always be a valid configuration.
func TestExampleConfigIsValid(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "examples", "metrics", "hana_sql_exporter.toml"))
	if err != nil {
		t.Fatalf("example config: %v", err)
	}
	// Every example metric must be eligible for at least one example tenant.
	for _, m := range cfg.Metrics {
		eligible := false
		for i := range cfg.Tenants {
			if m.AppliesTo(&cfg.Tenants[i]) {
				eligible = true
			}
		}
		if !eligible {
			t.Errorf("example metric %q applies to no example tenant", m.Name)
		}
	}
}
