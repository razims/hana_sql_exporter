// Package fakedb provides a minimal in-memory database/sql driver for tests.
//
// It lets tests exercise the exporter's query and row-handling code without a
// HANA instance: each query is answered by a Handler that returns the columns,
// column scan types, rows, delays and errors the test wants to simulate.
package fakedb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"time"
)

// Column describes one result column.
type Column struct {
	Name string
	// ScanType is reported via ColumnTypeScanType. nil means interface{}.
	ScanType reflect.Type
	// DBType is reported via ColumnTypeDatabaseTypeName (e.g. "DECIMAL").
	DBType string
}

// Result is the simulated outcome of one query.
type Result struct {
	Columns []Column
	Rows    [][]driver.Value
	// Delay is waited before the query returns. It honours context
	// cancellation, so it can be used to simulate slow queries and timeouts.
	Delay time.Duration
	// Err is returned by the query itself.
	Err error
	// RowsErr is returned by rows.Next after all rows have been delivered,
	// simulating a failure in the middle of streaming a result set.
	RowsErr error
}

// Handler answers a query.
type Handler func(query string, args []driver.NamedValue) Result

// Static returns a Handler that answers every query with r.
func Static(r Result) Handler {
	return func(string, []driver.NamedValue) Result { return r }
}

// Open returns a *sql.DB whose queries are answered by h.
func Open(h Handler) *sql.DB {
	return sql.OpenDB(&connector{h: h})
}

// OpenWithPing is like Open, but every ping returns ping().
func OpenWithPing(h Handler, ping func() error) *sql.DB {
	return sql.OpenDB(&connector{h: h, ping: ping})
}

// Common scan types, mirroring what go-hdb reports.
var (
	Int64      = reflect.TypeFor[int64]()
	Float64    = reflect.TypeFor[float64]()
	String     = reflect.TypeFor[string]()
	NullString = reflect.TypeFor[sql.NullString]()
	NullInt64  = reflect.TypeFor[sql.NullInt64]()
)

var errNotSupported = errors.New("fakedb: not supported")

type connector struct {
	h    Handler
	ping func() error
}

func (c *connector) Connect(context.Context) (driver.Conn, error) {
	return &conn{h: c.h, ping: c.ping}, nil
}
func (c *connector) Driver() driver.Driver { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return nil, errNotSupported }

type conn struct {
	h    Handler
	ping func() error
}

var (
	_ driver.QueryerContext = (*conn)(nil)
	_ driver.Pinger         = (*conn)(nil)
)

func (*conn) Prepare(string) (driver.Stmt, error) { return nil, errNotSupported }
func (*conn) Close() error                        { return nil }
func (*conn) Begin() (driver.Tx, error)           { return nil, errNotSupported }
func (c *conn) Ping(context.Context) error {
	if c.ping != nil {
		return c.ping()
	}
	return nil
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	res := c.h(query, args)
	if res.Delay > 0 {
		t := time.NewTimer(res.Delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if res.Err != nil {
		return nil, res.Err
	}
	return &rows{res: res}, nil
}

type rows struct {
	res Result
	pos int
}

var (
	_ driver.RowsColumnTypeScanType         = (*rows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*rows)(nil)
)

func (r *rows) Columns() []string {
	names := make([]string, len(r.res.Columns))
	for i, c := range r.res.Columns {
		names[i] = c.Name
	}
	return names
}

func (*rows) Close() error { return nil }

func (r *rows) Next(dest []driver.Value) error {
	if r.pos >= len(r.res.Rows) {
		if r.res.RowsErr != nil {
			return r.res.RowsErr
		}
		return io.EOF
	}
	copy(dest, r.res.Rows[r.pos])
	r.pos++
	return nil
}

func (r *rows) ColumnTypeScanType(i int) reflect.Type {
	if t := r.res.Columns[i].ScanType; t != nil {
		return t
	}
	return reflect.TypeFor[any]()
}

func (r *rows) ColumnTypeDatabaseTypeName(i int) string { return r.res.Columns[i].DBType }
