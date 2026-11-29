package cmd

import (
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/razims/hana_sql_exporter/internal/fakedb"
)

// configWithDB returns a one-metric, one-tenant config whose tenant connection
// answers every query with res.
func configWithDB(t *testing.T, res fakedb.Result) *Config {
	t.Helper()
	db := fakedb.Open(fakedb.Static(res))
	t.Cleanup(func() { _ = db.Close() })

	return &Config{
		Metrics: []MetricInfo{{
			Name:         "hdb_test",
			Help:         "test metric",
			MetricType:   "gauge",
			SQL:          "select allocated_size, port from <SCHEMA>.m_rs_memory",
			SchemaFilter: []string{"sys"},
		}},
		Tenants: []TenantInfo{{
			Name:    "d01",
			Usage:   "test",
			Schemas: []string{"sys"},
			conn:    db,
		}},
		Timeout: 1,
	}
}

func TestGetMetricData(t *testing.T) {
	valueAndPort := []fakedb.Column{
		{Name: "ALLOCATED_SIZE", ScanType: fakedb.Int64},
		{Name: "PORT", ScanType: fakedb.String},
	}

	tests := []struct {
		name string
		res  fakedb.Result
		want []MetricRecord
	}{
		{
			name: "value column plus label column",
			res: fakedb.Result{
				Columns: valueAndPort,
				Rows: [][]driver.Value{
					{int64(100), "30003"},
					{int64(250), "30040"},
				},
			},
			want: []MetricRecord{
				{Value: 100, Labels: []string{"tenant", "usage", "port"}, LabelValues: []string{"d01", "test", "30003"}},
				{Value: 250, Labels: []string{"tenant", "usage", "port"}, LabelValues: []string{"d01", "test", "30040"}},
			},
		},
		{
			name: "float value without label columns",
			res: fakedb.Result{
				Columns: []fakedb.Column{{Name: "V", ScanType: fakedb.Float64}},
				Rows:    [][]driver.Value{{1.5}},
			},
			want: []MetricRecord{
				{Value: 1.5, Labels: []string{"tenant", "usage"}, LabelValues: []string{"d01", "test"}},
			},
		},
		{
			name: "empty result set",
			res:  fakedb.Result{Columns: valueAndPort},
			want: nil,
		},
		{
			name: "string value column is rejected",
			res: fakedb.Result{
				Columns: []fakedb.Column{{Name: "V", ScanType: fakedb.String}},
				Rows:    [][]driver.Value{{"abc"}},
			},
			want: nil,
		},
		{
			name: "query error yields no records",
			res:  fakedb.Result{Err: errors.New("insufficient privilege")},
			want: nil,
		},
		{
			name: "error while streaming rows yields no records",
			res: fakedb.Result{
				Columns: valueAndPort,
				Rows:    [][]driver.Value{{int64(1), "30003"}},
				RowsErr: errors.New("connection reset"),
			},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := configWithDB(t, tt.res)

			got := config.GetMetricData(0, 0)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("GetMetricData() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetMetricDataSubstitutesSchema(t *testing.T) {
	var gotQuery string
	db := fakedb.Open(func(query string, _ []driver.NamedValue) fakedb.Result {
		gotQuery = query
		return fakedb.Result{Columns: []fakedb.Column{{Name: "V", ScanType: fakedb.Int64}}}
	})
	t.Cleanup(func() { _ = db.Close() })

	config := configWithDB(t, fakedb.Result{})
	config.Tenants[0].conn = db

	config.GetMetricData(0, 0)

	if want := "select allocated_size, port from sys.m_rs_memory"; gotQuery != want {
		t.Errorf("executed query = %q, want %q", gotQuery, want)
	}
}
