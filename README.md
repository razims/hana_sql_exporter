# SAP HANA SQL Exporter for Prometheus

[![CI](https://github.com/razims/hana_sql_exporter/actions/workflows/ci.yml/badge.svg)](https://github.com/razims/hana_sql_exporter/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/razims/hana_sql_exporter)](https://goreportcard.com/report/github.com/razims/hana_sql_exporter)

`hana_sql_exporter` monitors SAP HANA databases, and the SAP systems running on
them, with [Prometheus](https://prometheus.io) and [Grafana](https://grafana.com).
Every metric is a SQL query from the config file: the first column is the sample
value, every further column becomes a label.

- Any number of tenants, selected per metric by tags and schemas
- Passwords from files (e.g. Kubernetes Secrets, rotated without restart) or environment variables
- TLS to HANA (required for SAP HANA Cloud), TLS and basic auth for `/metrics`
- Bounded database load: per-tenant query concurrency, row limits, scrape deadlines that cancel running statements
- Failures stay local: an unreachable tenant or a broken query never fails the whole scrape, and is reported by the exporter's own metrics

## Installation

Download a binary from the [releases](https://github.com/razims/hana_sql_exporter/releases/latest),
use the container image `ghcr.io/razims/hana_sql_exporter`, or build it with Go 1.26 or later:

```sh
git clone https://github.com/razims/hana_sql_exporter.git
cd hana_sql_exporter
go build
```

## Database user

Create a dedicated, read-only user per tenant. The exporter only checks that a
query starts with `SELECT` or `WITH`; **that is not a security boundary**, so
the database user's privileges are what keep the exporter read-only.

```sql
CREATE USER monitor PASSWORD "<password>" NO FORCE_FIRST_PASSWORD_CHANGE;
ALTER USER monitor DISABLE PASSWORD LIFETIME;
GRANT MONITORING TO monitor;                 -- system views (M_* views)
GRANT SELECT ON SCHEMA SAPABAP1 TO monitor;  -- only for metrics on application tables
```

## Configuration

The config file is [TOML](https://toml.io). Unknown keys are rejected and all
problems are reported at once, so validate changes before deploying:

```sh
hana_sql_exporter check --config hana_sql_exporter.toml            # validate
hana_sql_exporter check --config hana_sql_exporter.toml --connect  # also connect and run every query once
```

A complete example is in [examples/metrics/hana_sql_exporter.toml](examples/metrics/hana_sql_exporter.toml).

```toml
[[tenants]]
  name = "d01"
  tags = ["abap", "erp"]
  connstr = "hana1.example.com:31041"
  user = "monitor"
  password_file = "/etc/hana_sql_exporter/secrets/d01"

[[metrics]]
  name = "hdb_jobs_cancelled_today"
  help = "SAP background jobs cancelled today (UTC)."
  metrictype = "gauge"
  tagfilter = ["abap"]
  schemafilter = ["sapabap1", "sapabap", "sapewm"]
  sql = "select count(*) from <SCHEMA>.tbtco where enddate = current_utcdate and status = 'A'"
```

### Tenants

| Key | Required | Description |
|---|---|---|
| `name` | yes | Unique name, exported as the `tenant` label. |
| `connstr` | yes | SQL endpoint as `host:port`: the tenant's own SQL port, or the system database's SQL port (`3<NN>13`) together with `database_name`. On the system database, `select database_name, sql_port from sys_databases.m_services where sql_port <> 0` lists the tenant SQL ports. |
| `database_name` | | Tenant database to route to through the system database at `connstr`, so only the system database port needs to be known. |
| `user` | yes | Database user. |
| `password_file` | | File holding the password (trailing newline ignored). Re-read after an authentication failure, so a rotated password is picked up without a restart. |
| `password_env` | | Environment variable holding the password. |
| `tags` | | Tags such as `abap`, `erp`, `systemdb`; see `tagfilter`. |
| `schemas` | | Schemas the user may read, in catalog spelling (usually upper case). If omitted, they are discovered from the user's effective privileges (including roles). |
| `tls.enabled` | | Encrypt the connection. Required for SAP HANA Cloud. |
| `tls.server_name` | | Host name to verify; defaults to the `connstr` host. |
| `tls.ca_file` | | PEM bundle of trusted CAs; defaults to the system CA pool. |
| `tls.insecure_skip_verify` | | Disable certificate verification (testing only). |

If neither `password_file` nor `password_env` is set, the password is read from
`HANA_SQL_EXPORTER_PASSWORD_<NAME>`: the tenant name upper-cased, every character
other than `A-Z` and `0-9` replaced by `_` (tenant `prod-1` → `HANA_SQL_EXPORTER_PASSWORD_PROD_1`).
Passwords never belong in the config file.

### Metrics

| Key | Required | Description |
|---|---|---|
| `name` | yes | Prometheus metric name (`[a-zA-Z_:][a-zA-Z0-9_:]*`). The prefixes `hana_sql_exporter_`, `go_`, `process_` and `promhttp_` are reserved. |
| `help` | yes | Help text. |
| `metrictype` | yes | `gauge` or `counter`. Use counters only for values that never decrease; daily totals that reset are gauges. |
| `sql` | yes | `SELECT` (or `WITH`) query, see below. |
| `tagfilter` | | The metric runs only on tenants carrying **all** of these tags. |
| `schemafilter` | | Candidate schemas for `<SCHEMA>`. The first one the tenant can read is used; tenants that can read none are skipped. Empty means `SYS`. |

Query results:

- The **first column** is the value. It must be numeric (integer, float, decimal or boolean). Rows with a `NULL` value are skipped.
- **Every further column** becomes a label, named after the column (lower-cased, other characters replaced by `_`; use aliases for expressions). Values are exported exactly as returned, apart from trimming surrounding whitespace. `NULL` becomes an empty value, which Prometheus treats as an absent label.
- The labels `tenant` and `usage` (from `SYS.M_DATABASE`) are added to every sample, so a query must not return columns with these names.
- Every row must have a distinct label set. Aggregate the rows or add a distinguishing column, e.g. `host` on scale-out systems.
- `<SCHEMA>` is replaced by the quoted schema name.

A query that violates these rules fails on its own (see `hana_sql_exporter_query_errors_total`). Other metrics and tenants are not affected.

## Running

```sh
export HANA_SQL_EXPORTER_PASSWORD_D02='...'
hana_sql_exporter web --config hana_sql_exporter.toml
```

Metrics are served at `http://localhost:9658/metrics`. `/healthz` is a liveness endpoint.
With basic auth enabled in `--web.config.file`, every path including `/healthz` requires
credentials, so use TCP probes in Kubernetes.

| Flag | Default | Description |
|---|---|---|
| `-c`, `--config` | `hana_sql_exporter.toml` | Config file. |
| `-t`, `--timeout` | `10s` | Maximum duration of a scrape. A shorter Prometheus scrape timeout takes precedence. Queries still running at the deadline are cancelled on the server. |
| `--query.max-concurrency` | `4` | Maximum concurrent queries per tenant, across all scrapes. |
| `--query.max-rows` | `1000` | Maximum rows per query and tenant. Larger results fail instead of creating unbounded series. |
| `--web.listen-address` | `:9658` | Listen address (repeatable). |
| `--web.config.file` | | [exporter-toolkit web config](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md) enabling TLS and basic auth, see [examples/web-config.yml](examples/web-config.yml). |
| `--web.telemetry-path` | `/metrics` | Metrics path. |
| `--web.max-requests` | `4` | Maximum concurrent scrapes; additional requests get HTTP 503. |
| `--log.level` | `info` | `debug`, `info`, `warn` or `error`. |
| `--log.format` | `logfmt` | `logfmt` or `json`. |

The exporter starts without waiting for the databases. Tenants that cannot be
reached are reported as down and retried on every scrape.

### Exporter metrics

| Metric | Description |
|---|---|
| `hana_sql_exporter_tenant_up{tenant}` | 1 if the tenant was reachable during the scrape. |
| `hana_sql_exporter_query_success{metric,tenant}` | 1 if the query succeeded during the scrape. |
| `hana_sql_exporter_query_duration_seconds{metric,tenant}` | Query duration. |
| `hana_sql_exporter_query_last_success_timestamp_seconds{metric,tenant}` | Time of the last successful query. |
| `hana_sql_exporter_query_errors_total{metric,tenant,reason}` | Failed queries; `reason` is `timeout`, `query`, `scan`, `value`, `labels`, `duplicate`, `row_limit` or `schema` (schema discovery failed, retried on the next scrape). Details are logged. |
| `hana_sql_exporter_scrape_duration_seconds` | Scrape duration. |
| `hana_sql_exporter_build_info` | Version information. |

Example alerts:

```yaml
- alert: HanaTenantDown
  expr: hana_sql_exporter_tenant_up == 0
  for: 5m
- alert: HanaMetricQueryFailing
  expr: hana_sql_exporter_query_success == 0
  for: 15m
```

### Docker

```sh
docker run -d --name hana_sql_exporter -p 9658:9658 \
  -v "$PWD/hana_sql_exporter.toml:/etc/hana_sql_exporter/hana_sql_exporter.toml:ro" \
  -e HANA_SQL_EXPORTER_PASSWORD_D01 \
  ghcr.io/razims/hana_sql_exporter:<version>
```

The image runs as a non-root user, contains CA certificates and expects the
config at `/etc/hana_sql_exporter/hana_sql_exporter.toml`.

### Kubernetes

[examples/kubernetes](examples/kubernetes) contains a Deployment with the
config in a ConfigMap and the passwords in a Secret mounted as files, plus a
Service, a NetworkPolicy restricting access to Prometheus and a ServiceMonitor
for the Prometheus Operator:

```sh
kubectl create namespace monitoring
kubectl -n monitoring create configmap hana-sql-exporter-config --from-file=hana_sql_exporter.toml
kubectl -n monitoring create secret generic hana-sql-exporter-passwords --from-file=d01=./d01.password
kubectl apply -f examples/kubernetes/hana-sql-exporter.yaml
```

### Prometheus

```yaml
scrape_configs:
  - job_name: hana
    scrape_interval: 60s
    scrape_timeout: 15s
    static_configs:
      - targets: ["hana-sql-exporter.monitoring.svc:9658"]
```

## Security

- `/metrics` can expose business data (order values, job names) and every scrape runs queries. Restrict network access, and enable TLS and basic auth with `--web.config.file` where Prometheus does not run on a trusted network.
- Use a dedicated database user with only the privileges the configured queries need.
- Keep passwords in files or environment variables managed by a secret store, never in the config file or a ConfigMap.
- Enable `tls` for tenants reached over untrusted networks.

## Upgrading from 1.x

Version 2 is a redesign with breaking changes:

- **Passwords:** the `pw` command and the encrypted `Secret` in the config file are gone. Remove the `Secret` entry and provide passwords via `password_file`, `password_env` or `HANA_SQL_EXPORTER_PASSWORD_<NAME>`. The old file stored the decryption key next to the encrypted passwords, so rotate any password that was kept in it.
- **Strict config:** unknown keys and invalid values are startup errors (`hana_sql_exporter check` lists them). `help` is now required. Keys are case-insensitive, so `ConnStr`, `MetricType` and `SQL` keep working.
- **Default config path:** `./hana_sql_exporter.toml` instead of `~/.hana_sql_exporter.toml`; in the image, `/etc/hana_sql_exporter/hana_sql_exporter.toml`.
- **Flags:** `--timeout` takes a duration (`10s`, not `10`) and defaults to 10s. `--port` is replaced by `--web.listen-address`.
- **Label values** are exported as returned by HANA, no longer lower-cased with spaces replaced by `_`. `tenant` is exported as written in the config, `usage` as returned by HANA (e.g. `PRODUCTION`). Adjust dashboards and alerts that match the old values.
- **Schema filter:** `SYS` is no longer appended to every `schemafilter`. A metric whose filter matches no readable schema is skipped on that tenant instead of running against `SYS`. An empty filter still means `SYS`.
- **Example metrics** were corrected (replication status, multi-host connection counts, per-database status) and daily totals changed from counters to gauges.

## License

Apache License 2.0, see [LICENSE](LICENSE).
