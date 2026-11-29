package cmd_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/razims/hana_sql_exporter/cmd"

	"github.com/stretchr/testify/assert"
)

// fixedData returns one deterministic record per (metric, tenant) pair.
func fixedData(mPos, tPos int) []cmd.MetricRecord {
	return []cmd.MetricRecord{{
		Value:       999,
		Labels:      []string{"l" + strconv.Itoa(mPos) + strconv.Itoa(tPos)},
		LabelValues: []string{"lv" + strconv.Itoa(mPos) + strconv.Itoa(tPos)},
	}}
}

func noData(int, int) []cmd.MetricRecord { return nil }

func record(mPos, tPos int) cmd.MetricRecord { return fixedData(mPos, tPos)[0] }

// CollectMetrics gathers metrics and tenants concurrently, so the order of
// both the returned metrics and their records is not deterministic.
var ignoreOrder = cmp.Options{
	cmpopts.SortSlices(func(a, b cmd.MetricData) bool { return a.Name < b.Name }),
	cmpopts.SortSlices(func(a, b cmd.MetricRecord) bool {
		return strings.Join(a.LabelValues, ",") < strings.Join(b.LabelValues, ",")
	}),
}

func Test_CollectMetrics(t *testing.T) {
	tests := []struct {
		name     string
		metrics  int
		tenants  int
		dataFunc func(mPos, tPos int) []cmd.MetricRecord
		want     []cmd.MetricData
	}{
		{name: "no metrics, no tenants", metrics: 0, tenants: 0, dataFunc: fixedData},
		{name: "no metrics, one tenant", metrics: 0, tenants: 1, dataFunc: fixedData},
		{name: "one metric, no tenants", metrics: 1, tenants: 0, dataFunc: fixedData},
		{
			name: "one metric, one tenant", metrics: 1, tenants: 1, dataFunc: fixedData,
			want: []cmd.MetricData{
				{Name: "m1", Help: "h1", MetricType: "gauge", Stats: []cmd.MetricRecord{record(0, 0)}},
			},
		},
		{
			name: "two metrics, one tenant", metrics: 2, tenants: 1, dataFunc: fixedData,
			want: []cmd.MetricData{
				{Name: "m1", Help: "h1", MetricType: "gauge", Stats: []cmd.MetricRecord{record(0, 0)}},
				{Name: "m2", Help: "h2", MetricType: "gauge", Stats: []cmd.MetricRecord{record(1, 0)}},
			},
		},
		{
			name: "one metric, two tenants", metrics: 1, tenants: 2, dataFunc: fixedData,
			want: []cmd.MetricData{
				{Name: "m1", Help: "h1", MetricType: "gauge", Stats: []cmd.MetricRecord{record(0, 0), record(0, 1)}},
			},
		},
		{
			name: "three metrics, three tenants", metrics: 3, tenants: 3, dataFunc: fixedData,
			want: []cmd.MetricData{
				{Name: "m1", Help: "h1", MetricType: "gauge", Stats: []cmd.MetricRecord{record(0, 0), record(0, 1), record(0, 2)}},
				{Name: "m2", Help: "h2", MetricType: "gauge", Stats: []cmd.MetricRecord{record(1, 0), record(1, 1), record(1, 2)}},
				{Name: "m3", Help: "h3", MetricType: "gauge", Stats: []cmd.MetricRecord{record(2, 0), record(2, 1), record(2, 2)}},
			},
		},
		{name: "data func returns nothing", metrics: 2, tenants: 3, dataFunc: noData},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := getTestConfig(tt.metrics, tt.tenants)
			config.DataFunc = tt.dataFunc

			got := config.CollectMetrics()
			if diff := cmp.Diff(tt.want, got, ignoreOrder); diff != "" {
				t.Errorf("CollectMetrics() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func Test_GetSelection(t *testing.T) {
	assert := assert.New(t)

	// tag not in tagfilter
	config := getTestConfig(3, 3)
	res := config.GetSelection(2, 2)
	assert.Equal(res, "")

	// only selects are allowed
	config = getTestConfig(4, 1)
	res = config.GetSelection(3, 0)
	assert.Equal(res, "")

	// metrics schema filter must include a tenant schema
	config = getTestConfig(2, 2)
	res = config.GetSelection(1, 1)
	assert.Equal(res, "")

	config = getTestConfig(1, 1)
	res = config.GetSelection(0, 0)
	assert.Equal(res, "select count(*) from sys.m_blocked_transactions")
}

func Test_AdaptSchemaFilter(t *testing.T) {

	var mi = []cmd.MetricInfo{
		{
			SchemaFilter: []string{},
		},
		{
			SchemaFilter: []string{},
		},
	}
	var config = cmd.Config{
		Metrics: mi,
	}

	assert := assert.New(t)

	config.AdaptSchemaFilter()
	for _, metric := range mi {
		b := cmd.ContainsString("sys", metric.SchemaFilter)
		assert.Equal(b, true)
	}
}

func Test_ContainsString(t *testing.T) {
	assert := assert.New(t)

	slice := []string{"S1", "s2", "S3", "s4"}
	resSlice := []bool{true, false, false}

	for i, s := range []string{"s3", "s5", ""} {

		b := cmd.ContainsString(s, slice)
		assert.Equal(b, resSlice[i])
	}

	b := cmd.ContainsString("S1", []string{})
	assert.Equal(b, false)
}

func Test_subSliceInSclice(t *testing.T) {
	assert := assert.New(t)

	refSlice := []string{"S1", "s2", "S3", "s4"}
	slices := [][]string{
		{"s1", "S2", "s3", "S4"},
		{"S2", "S4"},
		{"s8", "S2", "S5"},
		{"s0", "S5", "s7"},
		{},
	}
	resSlice := []bool{true, true, false, false, true}

	for i, slice := range slices {

		b := cmd.SubSliceInSlice(slice, refSlice)
		assert.Equal(b, resSlice[i])
	}

	b := cmd.SubSliceInSlice([]string{"s1", "s2"}, []string{})
	assert.Equal(b, false)
}

func Test_FirstValueInSclice(t *testing.T) {
	assert := assert.New(t)

	refSlice := []string{"S1", "S2", "S2"}
	slices := [][]string{
		{"s1", "s2", "s2"},
		{"s2", "s2"},
		{},
	}
	resSlice := []string{"s1", "s2", ""}

	for i, slice := range slices {

		s := cmd.FirstValueInSlice(slice, refSlice)
		assert.Equal(s, resSlice[i])
	}

	b := cmd.FirstValueInSlice([]string{"s1", "s2"}, []string{})
	assert.Equal(b, "")
}
