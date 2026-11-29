package collector

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/razims/hana_sql_exporter/internal/config"
)

func writeCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test ca"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTLSConfig(t *testing.T) {
	cfg, err := tlsConfig(&config.TLS{Enabled: true}, "hana.example.com:30015")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerName != "hana.example.com" {
		t.Errorf("ServerName = %q, want the connstr host", cfg.ServerName)
	}
	if cfg.RootCAs != nil {
		t.Error("RootCAs set without ca_file; want the system pool")
	}

	cfg, err = tlsConfig(&config.TLS{Enabled: true, ServerName: "override", CAFile: writeCA(t)}, "h:1")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerName != "override" || cfg.RootCAs == nil {
		t.Errorf("ServerName = %q, RootCAs = %v", cfg.ServerName, cfg.RootCAs)
	}

	notPEM := filepath.Join(t.TempDir(), "x.pem")
	_ = os.WriteFile(notPEM, []byte("nope"), 0o600)
	if _, err := tlsConfig(&config.TLS{Enabled: true, CAFile: notPEM}, "h:1"); err == nil {
		t.Error("ca_file without certificates accepted")
	}
	if _, err := tlsConfig(&config.TLS{Enabled: true, CAFile: "/does/not/exist"}, "h:1"); err == nil {
		t.Error("missing ca_file accepted")
	}
}

// OpenHDB must fail fast, without touching the network, when the password
// cannot be resolved, and must otherwise return an unconnected pool.
func TestOpenHDB(t *testing.T) {
	opts := Options{}
	opts.setDefaults()
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	tc := &config.Tenant{Name: "d01", ConnStr: "127.0.0.1:1", User: "u", PasswordEnv: "HANA_SQL_EXPORTER_TEST_UNSET"} //nolint:gosec // an environment variable name, not a credential
	if _, err := OpenHDB(tc, opts); err == nil {
		t.Fatal("OpenHDB succeeded without a password")
	}

	t.Setenv("HANA_SQL_EXPORTER_TEST_PW", "p@ss/word#%")
	tc.PasswordEnv = "HANA_SQL_EXPORTER_TEST_PW"
	tc.TLS = config.TLS{Enabled: true, CAFile: writeCA(t)}
	db, err := OpenHDB(tc, opts)
	if err != nil {
		t.Fatalf("OpenHDB() error = %v", err)
	}
	if got := db.Stats().MaxOpenConnections; got != opts.MaxConcurrency+1 {
		t.Errorf("MaxOpenConnections = %d, want %d", got, opts.MaxConcurrency+1)
	}
	_ = db.Close()
}

func TestPasswordRefresher(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(file, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refresh := passwordRefresher(&config.Tenant{Name: "d01", PasswordFile: file}, "old")

	if pw, ok := refresh(); ok {
		t.Fatalf("unchanged password reported as refreshed (%q)", pw)
	}
	if err := os.WriteFile(file, []byte("rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pw, ok := refresh(); !ok || pw != "rotated" {
		t.Fatalf("refresh() = %q, %v; want rotated, true", pw, ok)
	}
	if _, ok := refresh(); ok {
		t.Fatal("same rotated password reported as refreshed twice")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, ok := refresh(); ok {
		t.Fatal("unreadable password file reported as refreshed")
	}
}
