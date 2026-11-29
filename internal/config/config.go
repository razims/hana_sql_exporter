// Package config loads and validates the hana_sql_exporter configuration file.
//
// Decoding is strict: unknown keys are rejected so that typos fail at startup
// instead of silently disabling tenants or metrics. All validation problems
// are reported together.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

// SchemaPlaceholder is replaced with the resolved (quoted) schema name.
const SchemaPlaceholder = "<SCHEMA>"

// SelfMetricPrefix is reserved for the exporter's own metrics.
const SelfMetricPrefix = "hana_sql_exporter_"

// Reserved label names added to every metric by the exporter.
const (
	LabelTenant = "tenant"
	LabelUsage  = "usage"
)

// DefaultPasswordEnvPrefix is used to derive the password environment
// variable of a tenant that sets neither password_file nor password_env.
const DefaultPasswordEnvPrefix = "HANA_SQL_EXPORTER_PASSWORD_" //nolint:gosec // an environment variable name, not a credential

// Metric types.
const (
	TypeGauge   = "gauge"
	TypeCounter = "counter"
)

// Config is the root of the configuration file.
type Config struct {
	Tenants []Tenant `toml:"tenants"`
	Metrics []Metric `toml:"metrics"`
}

// Tenant describes one HANA database (tenant) to monitor.
type Tenant struct {
	// Name identifies the tenant; it is exported as the "tenant" label.
	Name string `toml:"name"`
	// Tags select which metrics apply to the tenant (see Metric.TagFilter).
	Tags []string `toml:"tags"`
	// ConnStr is the SQL endpoint as host:port: either the tenant's own SQL
	// port, or the system database's SQL port together with DatabaseName.
	ConnStr string `toml:"connstr"`
	// DatabaseName routes the connection through the system database at
	// ConnStr to the named tenant database, so only the system database's
	// SQL port (3<NN>13) needs to be known.
	DatabaseName string `toml:"database_name"`
	// User is the HANA database user.
	User string `toml:"user"`
	// PasswordFile is a file holding the password (e.g. a mounted
	// Kubernetes Secret). It is re-read when authentication fails, so a
	// rotated password is picked up without a restart.
	PasswordFile string `toml:"password_file"`
	// PasswordEnv names the environment variable holding the password.
	// If neither PasswordFile nor PasswordEnv is set, the variable
	// HANA_SQL_EXPORTER_PASSWORD_<NAME> is used (see PasswordEnvName).
	PasswordEnv string `toml:"password_env"`
	// Schemas optionally lists the schemas the user may read, using their
	// catalog spelling (usually upper case). When empty, the schemas are
	// discovered from the user's effective privileges.
	Schemas []string `toml:"schemas"`
	// TLS configures an encrypted connection to HANA.
	TLS TLS `toml:"tls"`
}

// TLS configures the connection encryption to HANA.
type TLS struct {
	Enabled bool `toml:"enabled"`
	// ServerName overrides the host name used to verify the certificate.
	ServerName string `toml:"server_name"`
	// CAFile is a PEM bundle of trusted CAs; the system pool is used if empty.
	CAFile string `toml:"ca_file"`
	// InsecureSkipVerify disables certificate verification. Testing only.
	InsecureSkipVerify bool `toml:"insecure_skip_verify"`
}

// Metric describes one SQL query exported as a Prometheus metric family.
//
// The first result column is the sample value and must be numeric; every
// further column becomes a label named after the (lower-cased) column name.
type Metric struct {
	Name       string `toml:"name"`
	Help       string `toml:"help"`
	MetricType string `toml:"metrictype"`
	// TagFilter restricts the metric to tenants carrying all of these tags.
	TagFilter []string `toml:"tagfilter"`
	// SchemaFilter lists candidate schemas for <SCHEMA>; the first one the
	// tenant can read is used. Empty means SYS. A tenant that can read
	// none of them is skipped for this metric.
	SchemaFilter []string `toml:"schemafilter"`
	SQL          string   `toml:"sql"`
}

// Load reads, strictly decodes and validates the configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(data)
}

// Parse strictly decodes and validates configuration data.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			return nil, fmt.Errorf("decode config: unknown keys:\n%s", strict.String())
		}
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var (
	metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	envNameRE    = regexp.MustCompile(`[^A-Z0-9]`)
)

// Validate reports every problem in the configuration as one joined error.
func (c *Config) Validate() error {
	var errs []error
	if len(c.Tenants) == 0 {
		errs = append(errs, errors.New("no tenants configured"))
	}
	if len(c.Metrics) == 0 {
		errs = append(errs, errors.New("no metrics configured"))
	}

	tenantNames := map[string]bool{}
	derivedEnv := map[string]string{} // derived password variable -> tenant
	for i := range c.Tenants {
		t := &c.Tenants[i]
		for _, err := range t.validate() {
			errs = append(errs, fmt.Errorf("tenant[%d] %q: %w", i, t.Name, err))
		}
		key := strings.ToLower(t.Name)
		if t.Name != "" && tenantNames[key] {
			errs = append(errs, fmt.Errorf("tenant[%d] %q: duplicate tenant name", i, t.Name))
		}
		tenantNames[key] = true
		// Distinct names like "d-01" and "d_01" derive the same variable;
		// sharing a password must be explicit (password_env).
		if t.Name != "" && t.PasswordFile == "" && t.PasswordEnv == "" {
			env := t.PasswordEnvName()
			if other, dup := derivedEnv[env]; dup {
				errs = append(errs, fmt.Errorf("tenant[%d] %q: derived password variable %s collides with tenant %q; set password_env or password_file", i, t.Name, env, other))
			}
			derivedEnv[env] = t.Name
		}
	}

	metricNames := map[string]bool{}
	for i := range c.Metrics {
		m := &c.Metrics[i]
		for _, err := range m.validate() {
			errs = append(errs, fmt.Errorf("metric[%d] %q: %w", i, m.Name, err))
		}
		if m.Name != "" && metricNames[m.Name] {
			errs = append(errs, fmt.Errorf("metric[%d] %q: duplicate metric name", i, m.Name))
		}
		metricNames[m.Name] = true
	}
	return errors.Join(errs...)
}

func (t *Tenant) validate() []error {
	var errs []error
	switch {
	case strings.TrimSpace(t.Name) == "":
		errs = append(errs, errors.New("name is required"))
	case strings.TrimSpace(t.Name) != t.Name:
		errs = append(errs, errors.New("name must not have leading or trailing spaces"))
	}
	if hasBlank(t.Tags) {
		errs = append(errs, errors.New("tags must not contain empty entries"))
	}
	if hasBlank(t.Schemas) {
		errs = append(errs, errors.New("schemas must not contain empty entries"))
	}
	if t.User == "" {
		errs = append(errs, errors.New("user is required"))
	}
	if t.ConnStr == "" {
		errs = append(errs, errors.New("connstr is required"))
	} else if host, port, err := net.SplitHostPort(t.ConnStr); err != nil || host == "" || port == "" || strings.ContainsAny(t.ConnStr, "@/?") {
		errs = append(errs, fmt.Errorf("connstr %q must be host:port (credentials and DSN options are not allowed)", t.ConnStr))
	}
	if t.PasswordFile != "" && t.PasswordEnv != "" {
		errs = append(errs, errors.New("password_file and password_env are mutually exclusive"))
	}
	if !t.TLS.Enabled && (t.TLS.ServerName != "" || t.TLS.CAFile != "" || t.TLS.InsecureSkipVerify) {
		errs = append(errs, errors.New("tls options are set but tls.enabled is false"))
	}
	return errs
}

func (m *Metric) validate() []error {
	var errs []error
	switch {
	case m.Name == "":
		errs = append(errs, errors.New("name is required"))
	case !metricNameRE.MatchString(m.Name):
		errs = append(errs, fmt.Errorf("name must match %s", metricNameRE))
	case hasReservedPrefix(m.Name):
		errs = append(errs, fmt.Errorf("name prefixes %v are reserved for the exporter's own and runtime metrics", reservedPrefixes))
	}
	if strings.TrimSpace(m.Help) == "" {
		errs = append(errs, errors.New("help is required"))
	}
	if t := strings.ToLower(strings.TrimSpace(m.MetricType)); t != TypeGauge && t != TypeCounter {
		errs = append(errs, fmt.Errorf("metrictype %q must be %q or %q", m.MetricType, TypeGauge, TypeCounter))
	}
	if hasBlank(m.TagFilter) {
		errs = append(errs, errors.New("tagfilter must not contain empty entries"))
	}
	if hasBlank(m.SchemaFilter) {
		errs = append(errs, errors.New("schemafilter must not contain empty entries"))
	}
	if strings.TrimSpace(m.SQL) == "" {
		errs = append(errs, errors.New("sql is required"))
	} else if !IsQuery(m.SQL) {
		errs = append(errs, errors.New("sql must be a SELECT or WITH query"))
	}
	return errs
}

func hasBlank(values []string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			return true
		}
	}
	return false
}

// reservedPrefixes are used by the exporter's own, Go runtime, process and
// HTTP handler metrics; user metrics must not collide with them.
var reservedPrefixes = []string{SelfMetricPrefix, "go_", "process_", "promhttp_"}

func hasReservedPrefix(name string) bool {
	for _, p := range reservedPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// IsCounter reports whether the metric is a counter (otherwise a gauge).
func (m *Metric) IsCounter() bool {
	return strings.EqualFold(strings.TrimSpace(m.MetricType), TypeCounter)
}

// AppliesTo reports whether every tag of the metric's TagFilter is carried
// by the tenant (case-insensitive). An empty filter applies to all tenants.
func (m *Metric) AppliesTo(t *Tenant) bool {
	for _, want := range m.TagFilter {
		found := false
		for _, have := range t.Tags {
			if strings.EqualFold(want, have) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// IsQuery reports whether sql, after leading whitespace and comments, starts
// with SELECT or WITH. This is a configuration sanity check, not a security
// boundary: use a read-only database user.
func IsQuery(sql string) bool {
	s := sql
	for {
		s = strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(s, "--"):
			i := strings.IndexByte(s, '\n')
			if i < 0 {
				return false
			}
			s = s[i+1:]
		case strings.HasPrefix(s, "/*"):
			i := strings.Index(s, "*/")
			if i < 0 {
				return false
			}
			s = s[i+2:]
		default:
			s = strings.TrimLeft(s, "( \t\r\n")
			end := strings.IndexFunc(s, func(r rune) bool { return !unicode.IsLetter(r) })
			if end < 0 {
				end = len(s)
			}
			word := strings.ToLower(s[:end])
			return word == "select" || word == "with"
		}
	}
}

// PasswordEnvName returns the environment variable holding the password when
// PasswordFile is not used: PasswordEnv if set, otherwise
// HANA_SQL_EXPORTER_PASSWORD_<NAME> with NAME upper-cased and every character
// outside [A-Z0-9] replaced by '_'.
func (t *Tenant) PasswordEnvName() string {
	if t.PasswordEnv != "" {
		return t.PasswordEnv
	}
	return DefaultPasswordEnvPrefix + envNameRE.ReplaceAllString(strings.ToUpper(t.Name), "_")
}

// Password resolves the tenant password from its file or environment
// variable. A trailing newline in the file is ignored.
func (t *Tenant) Password() (string, error) {
	if t.PasswordFile != "" {
		b, err := os.ReadFile(t.PasswordFile)
		if err != nil {
			return "", fmt.Errorf("read password file: %w", err)
		}
		pw := strings.TrimRight(string(b), "\r\n")
		if pw == "" {
			return "", fmt.Errorf("password file %s is empty", t.PasswordFile)
		}
		return pw, nil
	}
	name := t.PasswordEnvName()
	pw, ok := os.LookupEnv(name)
	if !ok || pw == "" {
		return "", fmt.Errorf("password environment variable %s is not set", name)
	}
	return pw, nil
}
