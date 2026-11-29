package collector

import (
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"
)

// fakeDecimal implements the database/sql decimal decomposition, like the
// DECIMAL values returned by go-hdb.
type fakeDecimal struct {
	form     byte
	negative bool
	coef     int64
	exp      int32
}

func (d fakeDecimal) Decompose([]byte) (byte, bool, []byte, int32) {
	return d.form, d.negative, big.NewInt(d.coef).Bytes(), d.exp
}

// fakeRat mimics go-hdb's decimal AsRat accessor.
type fakeRat struct{ r *big.Rat }

func (f fakeRat) AsRat(v *big.Rat) { v.Set(f.r) }

func TestToFloat(t *testing.T) {
	tests := []struct {
		name    string
		in      any
		want    float64
		wantErr bool
		null    bool
	}{
		{name: "int64", in: int64(42), want: 42},
		{name: "int32", in: int32(-7), want: -7},
		{name: "float64", in: 1.25, want: 1.25},
		{name: "float32", in: float32(0.5), want: 0.5},
		{name: "bool true", in: true, want: 1},
		{name: "bool false", in: false, want: 0},
		{name: "*big.Rat", in: big.NewRat(3, 2), want: 1.5},
		{name: "AsRat decimal", in: fakeRat{big.NewRat(-5, 4)}, want: -1.25},
		{name: "decomposed decimal 123.45", in: fakeDecimal{coef: 12345, exp: -2}, want: 123.45},
		{name: "decomposed negative decimal", in: fakeDecimal{negative: true, coef: 5, exp: 3}, want: -5000},
		{name: "decomposed infinity", in: fakeDecimal{form: 1}, want: math.Inf(1)},
		{name: "NULL", in: nil, null: true, wantErr: true},
		{name: "string is rejected", in: "123", wantErr: true},
		{name: "bytes are rejected", in: []byte("1"), wantErr: true},
		{name: "time is rejected", in: time.Now(), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := toFloat(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("toFloat(%v) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if tt.null != errors.Is(err, errNull) {
				t.Fatalf("toFloat(%v) null = %v, want %v", tt.in, errors.Is(err, errNull), tt.null)
			}
			if err == nil && got != tt.want {
				t.Errorf("toFloat(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestToLabel(t *testing.T) {
	ts := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		in      any
		want    string
		wantErr bool
	}{
		{name: "string kept as is (no lowercasing, spaces kept)", in: "  Sales Org ZOR  ", want: "Sales Org ZOR"},
		{name: "bytes", in: []byte("indexserver"), want: "indexserver"},
		{name: "int", in: int64(30003), want: "30003"},
		{name: "float", in: 2.5, want: "2.5"},
		{name: "bool", in: true, want: "true"},
		{name: "time", in: ts, want: "2026-11-29T12:00:00Z"},
		{name: "decimal", in: fakeDecimal{coef: 105, exp: -1}, want: "10.5"},
		{name: "NULL becomes empty", in: nil, want: ""},
		{name: "invalid utf-8", in: []byte{0xff, 0xfe}, wantErr: true},
		{name: "unsupported type", in: struct{}{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := toLabel(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("toLabel(%v) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("toLabel(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestLabelName(t *testing.T) {
	tests := map[string]string{
		"PORT":           "port",
		"SERVICE_NAME":   "service_name",
		"S.SERVICE_NAME": "s_service_name",
		"COUNT(*)":       "count___",
		"1ST":            "_1st",
		"":               "_",
	}
	for in, want := range tests {
		if got := labelName(in); got != want {
			t.Errorf("labelName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLabelNames(t *testing.T) {
	got, err := labelNames([]string{"VALUE", "HOST", "PORT"})
	if err != nil || strings.Join(got, ",") != "tenant,usage,host,port" {
		t.Fatalf("labelNames() = %v, %v", got, err)
	}

	for _, cols := range [][]string{
		{"V", "TENANT"},       // collides with the exporter's tenant label
		{"V", "Usage"},        // collides with the exporter's usage label
		{"V", "PORT", "port"}, // duplicate after lower-casing
		{"V", "__NAME__"},     // reserved internal label
		{"V", "A.B", "A_B"},   // duplicate after sanitizing
	} {
		if _, err := labelNames(cols); err == nil {
			t.Errorf("labelNames(%v) succeeded, want error", cols)
		}
	}
}

func TestResolveSchema(t *testing.T) {
	readable := []string{"SAPABAP1", "Mixed"}
	tests := []struct {
		filter []string
		want   string
		ok     bool
	}{
		{nil, "SYS", true},
		{[]string{"sys"}, "SYS", true},
		{[]string{"sapabap1"}, "SAPABAP1", true},           // catalog spelling wins
		{[]string{"sapewm", "SAPABAP1"}, "SAPABAP1", true}, // first readable entry
		{[]string{"mixed"}, "Mixed", true},
		{[]string{"sapewm"}, "", false}, // no silent fallback to SYS
		{[]string{"sapewm", "sys"}, "SYS", true},
	}
	for _, tt := range tests {
		got, ok := resolveSchema(tt.filter, readable)
		if got != tt.want || ok != tt.ok {
			t.Errorf("resolveSchema(%v) = %q, %v; want %q, %v", tt.filter, got, ok, tt.want, tt.ok)
		}
	}
}

func TestBuildSQL(t *testing.T) {
	got := buildSQL("select count(*) from <SCHEMA>.m_table_locks", `SAP"X`)
	if want := `select count(*) from "SAP""X".m_table_locks`; got != want {
		t.Errorf("buildSQL() = %q, want %q", got, want)
	}
}
