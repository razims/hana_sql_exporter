package collector

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	hdb "github.com/SAP/go-hdb/driver"

	"github.com/razims/hana_sql_exporter/internal/config"
)

// OpenFunc opens a connection pool for a tenant. The returned pool is not
// expected to have connected yet.
type OpenFunc func(t *config.Tenant, opts Options) (*sql.DB, error)

// errClosed is returned for tenants used after Exporter.Close.
var errClosed = errors.New("exporter is closed")

// tenantInfo is discovered from the database and refreshed periodically.
type tenantInfo struct {
	usage   string
	schemas []string // readable schemas, catalog spelling
	// schemaErr is set when schema discovery failed and no earlier result
	// is available; metrics that need a schema then fail visibly.
	schemaErr error
}

// tenant holds the connection state of one configured tenant. Tenants are
// never dropped: a tenant that cannot be reached is reported as down and
// retried on every scrape.
type tenant struct {
	cfg    *config.Tenant
	opts   Options
	logger *slog.Logger
	sem    chan struct{} // bounds concurrent queries against this tenant

	// lock is a context-aware mutex (capacity 1) guarding the fields below,
	// so a scrape waiting for another scrape's connect gives up at its own
	// deadline.
	lock     chan struct{}
	db       *sql.DB
	info     *tenantInfo
	infoTime time.Time
	closed   bool
}

func newTenant(cfg *config.Tenant, opts Options) *tenant {
	return &tenant{
		cfg:    cfg,
		opts:   opts,
		logger: opts.Logger.With("tenant", cfg.Name),
		sem:    make(chan struct{}, opts.MaxConcurrency),
		lock:   make(chan struct{}, 1),
	}
}

// ready returns a usable pool and the tenant info, connecting, pinging and
// (re)discovering as needed. An error means the tenant is down.
func (t *tenant) ready(ctx context.Context) (*sql.DB, tenantInfo, error) {
	select {
	case t.lock <- struct{}{}:
		defer func() { <-t.lock }()
	case <-ctx.Done():
		return nil, tenantInfo{}, fmt.Errorf("waiting for a concurrent connect: %w", ctx.Err())
	}
	if t.closed {
		return nil, tenantInfo{}, errClosed
	}

	if t.db == nil {
		db, err := t.opts.Open(t.cfg, t.opts)
		if err != nil {
			return nil, tenantInfo{}, fmt.Errorf("open: %w", err)
		}
		t.db = db
	}
	if err := t.db.PingContext(ctx); err != nil {
		return nil, tenantInfo{}, fmt.Errorf("ping: %w", err)
	}

	if t.info == nil || t.opts.now().Sub(t.infoTime) >= t.opts.DiscoveryInterval {
		info, err := t.discover(ctx)
		switch {
		case err != nil && t.info == nil:
			return nil, tenantInfo{}, fmt.Errorf("discover: %w", err)
		case err != nil:
			// infoTime is unchanged, so discovery is retried next scrape.
			t.logger.Warn("refreshing tenant info failed; keeping previous info", "err", err)
		default:
			t.infoTime = t.opts.now()
			if info.schemaErr != nil {
				t.infoTime = time.Time{} // retry discovery on the next scrape
				if t.info != nil && t.info.schemaErr == nil {
					info.schemas, info.schemaErr = t.info.schemas, nil // keep the last good result
				}
			}
			t.info = &info
		}
	}
	return t.db, *t.info, nil
}

const (
	usageQuery       = `SELECT USAGE FROM SYS.M_DATABASE`
	currentUserQuery = `SELECT CURRENT_USER FROM DUMMY`
	// EFFECTIVE_PRIVILEGES includes privileges granted through roles and
	// requires USER_NAME in the WHERE clause.
	effectiveSchemasQuery = `SELECT DISTINCT SCHEMA_NAME FROM SYS.EFFECTIVE_PRIVILEGES ` +
		`WHERE USER_NAME = ? AND OBJECT_TYPE = 'SCHEMA' AND PRIVILEGE = 'SELECT'`
	// GRANTED_PRIVILEGES only lists direct grants; used as a fallback.
	grantedSchemasQuery = `SELECT DISTINCT SCHEMA_NAME FROM SYS.GRANTED_PRIVILEGES ` +
		`WHERE GRANTEE = ? AND OBJECT_TYPE = 'SCHEMA'`
)

// discover reads the tenant usage and the schemas the user can read. A
// failing schema discovery is not fatal: it is recorded in schemaErr and
// retried on the next scrape, while metrics on SYS keep working.
func (t *tenant) discover(ctx context.Context) (tenantInfo, error) {
	var info tenantInfo
	var usage sql.NullString
	if err := t.db.QueryRowContext(ctx, usageQuery).Scan(&usage); err != nil {
		return info, fmt.Errorf("read usage: %w", err)
	}
	info.usage = strings.TrimSpace(usage.String)

	if len(t.cfg.Schemas) > 0 {
		info.schemas = t.cfg.Schemas
		return info, nil
	}
	schemas, err := t.discoverSchemas(ctx)
	if err != nil {
		t.logger.Warn("schema discovery failed; retrying on the next scrape (set tenant schemas explicitly to skip discovery)", "err", err)
		info.schemaErr = fmt.Errorf("schema discovery failed: %w", err)
	}
	info.schemas = schemas
	return info, nil
}

func (t *tenant) discoverSchemas(ctx context.Context) ([]string, error) {
	var user string
	if err := t.db.QueryRowContext(ctx, currentUserQuery).Scan(&user); err != nil {
		return nil, fmt.Errorf("read current user: %w", err)
	}
	schemas, err := querySchemas(ctx, t.db, effectiveSchemasQuery, user)
	if err == nil {
		return schemas, nil
	}
	t.logger.Debug("EFFECTIVE_PRIVILEGES not usable; falling back to GRANTED_PRIVILEGES", "err", err)
	return querySchemas(ctx, t.db, grantedSchemasQuery, user)
}

func querySchemas(ctx context.Context, db *sql.DB, query, user string) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var schemas []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		schemas = append(schemas, s)
	}
	return schemas, rows.Err()
}

// acquire takes a query slot of the tenant, honouring ctx.
func (t *tenant) acquire(ctx context.Context) error {
	select {
	case t.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *tenant) release() { <-t.sem }

func (t *tenant) close() error {
	t.lock <- struct{}{}
	defer func() { <-t.lock }()
	t.closed = true
	if t.db == nil {
		return nil
	}
	err := t.db.Close()
	t.db, t.info = nil, nil
	return err
}

// OpenHDB opens a go-hdb connection pool for the tenant. Credentials are
// passed as separate fields (never via a DSN), the password is re-read from
// its source after an authentication failure, and statements are cancelled
// on the server when the scrape context ends.
func OpenHDB(t *config.Tenant, opts Options) (*sql.DB, error) {
	password, err := t.Password()
	if err != nil {
		return nil, err
	}
	cc := hdb.NewConnectorConfig()
	cc.Host = t.ConnStr
	cc.DatabaseName = t.DatabaseName
	cc.Username = t.User
	cc.Password = password
	cc.RefreshPassword = passwordRefresher(t, password)
	cc.ApplicationName = "hana_sql_exporter"
	cc.DialTimeout = opts.Timeout
	cc.ReadTimeout = opts.Timeout
	cc.WriteTimeout = opts.Timeout
	cc.CancelTimeout = 2 * time.Second
	cc.PingInterval = 0 // the exporter pings explicitly on every scrape
	cc.Logger = opts.Logger.With("tenant", t.Name, "component", "go-hdb")
	if t.TLS.Enabled {
		tlsConfig, err := tlsConfig(&t.TLS, t.ConnStr)
		if err != nil {
			return nil, err
		}
		cc.TLSConfig = tlsConfig
	}

	connector, err := hdb.NewConfigConnector(cc)
	if err != nil {
		return nil, fmt.Errorf("create connector: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(opts.MaxConcurrency + 1) // +1 for ping and discovery
	db.SetMaxIdleConns(opts.MaxConcurrency + 1)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}

// tlsConfig builds the client TLS configuration. The server name defaults to
// the host of connStr, as go-hdb does not derive it.
// passwordRefresher returns go-hdb's RefreshPassword callback: after an
// authentication failure it re-reads the password and reports whether it
// changed. go-hdb may call it concurrently.
func passwordRefresher(t *config.Tenant, current string) func() (string, bool) {
	var mu sync.Mutex
	return func() (string, bool) {
		pw, err := t.Password()
		mu.Lock()
		defer mu.Unlock()
		if err != nil || pw == current {
			return "", false
		}
		current = pw
		return pw, true
	}
}

func tlsConfig(c *config.TLS, connStr string) (*tls.Config, error) {
	serverName := c.ServerName
	if serverName == "" {
		host, _, err := net.SplitHostPort(connStr)
		if err != nil {
			return nil, fmt.Errorf("derive tls server name: %w", err)
		}
		serverName = host
	}
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         serverName,
		InsecureSkipVerify: c.InsecureSkipVerify, //nolint:gosec // explicit, documented opt-in for testing
	}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read tls ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("tls ca_file contains no PEM certificates")
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}
