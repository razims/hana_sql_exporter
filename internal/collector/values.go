package collector

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/razims/hana_sql_exporter/internal/config"
)

// errNull marks a NULL sample value; such rows are skipped.
var errNull = errors.New("value is NULL")

// decimalDecomposer is implemented by decimal driver values, e.g. go-hdb's
// DECIMAL type (see database/sql's decimal interface).
type decimalDecomposer interface {
	Decompose(buf []byte) (form byte, negative bool, coefficient []byte, exponent int32)
}

// ratValuer is implemented by go-hdb decimal values.
type ratValuer interface {
	AsRat(v *big.Rat)
}

// toFloat converts a scanned driver value of the first result column into a
// sample value. NULL yields errNull; non-numeric values are an error.
func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case nil:
		return 0, errNull
	case int64:
		return float64(x), nil
	case int32:
		return float64(x), nil
	case int16:
		return float64(x), nil
	case int8:
		return float64(x), nil
	case int:
		return float64(x), nil
	case uint:
		return float64(x), nil
	case uint16:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case uint32:
		return float64(x), nil
	case uint8:
		return float64(x), nil
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case *big.Rat:
		f, _ := x.Float64()
		return f, nil
	case ratValuer:
		r := new(big.Rat)
		x.AsRat(r)
		f, _ := r.Float64()
		return f, nil
	case decimalDecomposer:
		return decomposeToFloat(x)
	default:
		return 0, fmt.Errorf("first column must be numeric, got %T", v)
	}
}

// decomposeToFloat converts a decimal in coefficient/exponent form.
func decomposeToFloat(d decimalDecomposer) (float64, error) {
	form, negative, coefficient, exponent := d.Decompose(nil)
	sign := 1.0
	if negative {
		sign = -1
	}
	switch form {
	case 0: // finite
	case 1:
		return math.Inf(int(sign)), nil
	default:
		return math.NaN(), nil
	}
	r := new(big.Rat).SetInt(new(big.Int).SetBytes(coefficient))
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(abs32(exponent))), nil)
	if exponent >= 0 {
		r.Mul(r, new(big.Rat).SetInt(scale))
	} else {
		r.Quo(r, new(big.Rat).SetInt(scale))
	}
	f, _ := r.Float64()
	return sign * f, nil
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// toLabel converts a scanned driver value of a label column into a label
// value. Values are kept as returned by HANA, only surrounding whitespace is
// trimmed. NULL becomes the empty string, which Prometheus treats as an
// absent label.
func toLabel(v any) (string, error) {
	var s string
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		s = x
	case []byte:
		s = string(x)
	case int64:
		s = strconv.FormatInt(x, 10)
	case int32, int16, int8, int, uint, uint64, uint32, uint16, uint8:
		s = fmt.Sprint(x)
	case float64:
		s = strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		s = strconv.FormatFloat(float64(x), 'f', -1, 32)
	case bool:
		s = strconv.FormatBool(x)
	case time.Time:
		s = x.Format(time.RFC3339Nano)
	case *big.Rat, ratValuer, decimalDecomposer:
		f, err := toFloat(x)
		if err != nil {
			return "", err
		}
		s = strconv.FormatFloat(f, 'f', -1, 64)
	case fmt.Stringer:
		s = x.String()
	default:
		return "", fmt.Errorf("unsupported label value type %T", v)
	}
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) {
		return "", errors.New("label value is not valid UTF-8")
	}
	return s, nil
}

// labelName turns a result column name into a Prometheus label name:
// lower-cased, every character outside [a-z0-9_] replaced by '_', and a
// leading digit prefixed with '_'.
func labelName(column string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(column)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		name = "_" + name
	}
	return name
}

// labelNames builds the label names of a result: the exporter's tenant and
// usage labels followed by one label per column after the first. Reserved,
// duplicate and internal ("__") names are rejected.
func labelNames(columns []string) ([]string, error) {
	names := []string{config.LabelTenant, config.LabelUsage}
	seen := map[string]string{config.LabelTenant: "(exporter)", config.LabelUsage: "(exporter)"}
	for _, col := range columns[1:] {
		n := labelName(col)
		if strings.HasPrefix(n, "__") {
			return nil, fmt.Errorf("column %q maps to reserved label name %q", col, n)
		}
		if prev, dup := seen[n]; dup {
			return nil, fmt.Errorf("column %q maps to label %q, which is already used by %s; alias the column", col, n, prev)
		}
		seen[n] = fmt.Sprintf("column %q", col)
		names = append(names, n)
	}
	return names, nil
}

// quoteIdent quotes a SQL identifier for HANA.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// resolveSchema picks the schema for a metric on a tenant. An empty filter
// means SYS. Otherwise the first filter entry the tenant can read wins; the
// tenant's catalog spelling is returned. SYS is always readable.
func resolveSchema(filter, readable []string) (string, bool) {
	if len(filter) == 0 {
		return "SYS", true
	}
	for _, want := range filter {
		if strings.EqualFold(want, "SYS") {
			return "SYS", true
		}
		for _, have := range readable {
			if strings.EqualFold(want, have) {
				return have, true
			}
		}
	}
	return "", false
}

// buildSQL substitutes the schema placeholder with the quoted schema.
func buildSQL(sql, schema string) string {
	return strings.ReplaceAll(sql, config.SchemaPlaceholder, quoteIdent(schema))
}
