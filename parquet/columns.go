package parquet

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/tidwall/gjson"
)

// A batch ends after maxBatchRows rows or before its keys and values pass
// maxBatchBytes, so that the pages of the file stay readable.
const (
	maxBatchRows  = 8192
	maxBatchBytes = 8 << 20
)

type column struct {
	field arrow.Field
	path  string                        // of a configured column, "" for the others
	fill  func(b array.Builder, r *row) // appends one value or null
}

// builtin are the columns that SQL and the file have whatever Config.Columns says.
var builtin = []column{
	{
		field: arrow.Field{Name: "key", Type: arrow.BinaryTypes.String},
		fill: func(b array.Builder, r *row) {
			appendText(b, r.key)
		},
	},
	{
		field: arrow.Field{Name: "value", Type: arrow.BinaryTypes.Binary},
		fill: func(b array.Builder, r *row) {
			b.(*array.BinaryBuilder).Append(r.value)
		},
	},
	{
		field: arrow.Field{Name: "size", Type: arrow.PrimitiveTypes.Int64},
		fill: func(b array.Builder, r *row) {
			b.(*array.Int64Builder).Append(int64(len(r.value)))
		},
	},
	{
		field: arrow.Field{Name: "created_at", Type: arrow.FixedWidthTypes.Timestamp_us},
		fill: func(b array.Builder, r *row) {
			b.(*array.TimestampBuilder).Append(arrow.Timestamp(r.created))
		},
	},
	{
		field: arrow.Field{Name: "expires_at", Type: arrow.FixedWidthTypes.Timestamp_us, Nullable: true},
		fill: func(b array.Builder, r *row) {
			if r.expires == 0 {
				b.AppendNull()
				return
			}
			b.(*array.TimestampBuilder).Append(arrow.Timestamp(r.expires))
		},
	},
}

// keyBytes keeps the exact bytes of a key that the key column cannot hold. Only
// the file has it.
var keyBytes = column{
	field: arrow.Field{Name: "key_bytes", Type: arrow.BinaryTypes.Binary, Nullable: true},
	fill: func(b array.Builder, r *row) {
		if utf8.ValidString(r.key) {
			b.AppendNull()
			return
		}
		b.(*array.BinaryBuilder).AppendString(r.key)
	},
}

// tableColumns returns the columns of the SQL table. cols must have their paths
// filled in, as configDefault does.
func tableColumns(cols []Column) []column {
	out := slices.Clone(builtin)
	for _, col := range cols {
		out = append(out, jsonColumn(col))
	}
	return out
}

// fileColumns returns the columns of the Parquet file.
func fileColumns(cols []Column) []column {
	return slices.Insert(tableColumns(cols), len(builtin), keyBytes)
}

func schemaOf(cols []column) *arrow.Schema {
	fields := make([]arrow.Field, len(cols))
	for i := range cols {
		fields[i] = cols[i].field
	}
	return arrow.NewSchema(fields, nil)
}

// fits returns how many of rows go into the next batch, at least one if there is
// any, and the size of their keys and values.
func fits(rows []row) (n, size int) {
	for n < min(len(rows), maxBatchRows) {
		more := len(rows[n].key) + len(rows[n].value)
		if n > 0 && size+more > maxBatchBytes {
			break
		}
		n, size = n+1, size+more
	}
	return n, size
}

// buildBatch returns rows as a batch of cols, which schema must describe. The
// caller releases it.
func buildBatch(schema *arrow.Schema, cols []column, rows []row) arrow.RecordBatch {
	arrs := make([]arrow.Array, len(cols))
	for i, col := range cols {
		b := array.NewBuilder(memory.DefaultAllocator, col.field.Type)
		b.Reserve(len(rows))
		for j := range rows {
			col.fill(b, &rows[j])
		}
		arrs[i] = b.NewArray()
		b.Release()
	}
	// The number of rows is given, because there may be no column to tell it.
	batch := array.NewRecordBatch(schema, arrs, int64(len(rows)))
	for _, a := range arrs {
		a.Release()
	}
	return batch
}

// jsonColumn returns the column of a field of JSON values.
func jsonColumn(col Column) column {
	names := strings.Split(col.Path, ".")
	for i, name := range names {
		// A name is taken as it is, not as gjson's query syntax. With a backslash in front
		// of it, a number is not the index of an array either.
		names[i] = gjson.Escape(name)
		if '0' <= name[0] && name[0] <= '9' {
			names[i] = `\` + names[i]
		}
	}
	path := strings.Join(names, ".") // one search, because each takes time for all that it passes

	var typ arrow.DataType
	var add func(b array.Builder, v gjson.Result) bool // false if v has another type
	switch col.Type {
	case Int:
		typ, add = arrow.PrimitiveTypes.Int64, addInt
	case Float:
		typ, add = arrow.PrimitiveTypes.Float64, addFloat
	case Bool:
		typ, add = arrow.FixedWidthTypes.Boolean, addBool
	default:
		typ, add = arrow.BinaryTypes.String, addString
	}

	return column{
		path:  col.Path,
		field: arrow.Field{Name: col.Name, Type: typ, Nullable: true},
		fill: func(b array.Builder, r *row) {
			if !isObject(r) || !add(b, lookup(r.value, path)) {
				b.AppendNull()
			}
		},
	}
}

// isObject reports whether the value is a valid JSON object. The answer is kept
// in r, so that a value is checked once for all columns.
func isObject(r *row) bool {
	if r.object == 0 {
		r.object = -1
		// The first byte rules out most other values without reading them. Not
		// gjson's own check: it recurses for each level of nesting without a
		// limit, and a stack overflow ends the process. json.Valid refuses more
		// than 10,000 levels.
		start := bytes.TrimLeft(r.value, " \t\r\n")
		if len(start) > 0 && start[0] == '{' && json.Valid(r.value) {
			r.object = 1
		}
	}
	return r.object == 1
}

// lookup returns the field at path. The result points into object instead of holding a
// copy, as that of gjson.GetBytes would. That is safe because a stored value never
// changes and the builders copy what they keep.
func lookup(object []byte, path string) gjson.Result {
	return gjson.Get(unsafe.String(unsafe.SliceData(object), len(object)), path)
}

// appendText replaces what is not valid UTF-8, because one such value makes
// every query on its column fail.
func appendText(b array.Builder, s string) {
	b.(*array.StringBuilder).Append(strings.ToValidUTF8(s, "\uFFFD"))
}

func addString(b array.Builder, v gjson.Result) bool {
	if v.Type != gjson.String {
		return false
	}
	appendText(b, v.Str)
	return true
}

func addInt(b array.Builder, v gjson.Result) bool {
	if v.Type != gjson.Number {
		return false
	}
	n, ok := wholeNumber(v.Raw)
	if ok {
		b.(*array.Int64Builder).Append(n)
	}
	return ok
}

// wholeNumber returns the value of a JSON number if it is whole and fits an
// int64. It works on the digits, because a float64 rounds and math/big needs
// gigabytes for 1e999999999.
func wholeNumber(number string) (int64, bool) {
	n, err := strconv.ParseInt(number, 10, 64)
	if err == nil {
		return n, true
	}
	if !strings.ContainsAny(number, ".eE") {
		return 0, false // out of range
	}

	// 45.0 and 1e3 are whole numbers too.
	mantissa, exponent := number, int64(0)
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		mantissa = number[:i]
		// An exponent out of range comes back as the nearest int32, which is as
		// far out of reach as the real one. Its syntax is already checked.
		exponent, _ = strconv.ParseInt(number[i+1:], 10, 32)
	}
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	before, after, _ := strings.Cut(mantissa, ".")

	// The number is 0.digits times ten to the power of point.
	digits := strings.TrimLeft(before+after, "0")
	point := int64(len(digits)-len(after)) + exponent
	digits = strings.TrimRight(digits, "0")
	switch {
	case digits == "":
		return 0, true
	case point < int64(len(digits)), point > 19: // a fraction, or too large
		return 0, false
	}
	digits += strings.Repeat("0", int(point)-len(digits))
	if negative {
		digits = "-" + digits
	}
	n, err = strconv.ParseInt(digits, 10, 64)
	return n, err == nil
}

func addFloat(b array.Builder, v gjson.Result) bool {
	if v.Type != gjson.Number {
		return false
	}
	f, err := strconv.ParseFloat(v.Raw, 64)
	if err != nil {
		return false
	}
	b.(*array.Float64Builder).Append(f)
	return true
}

func addBool(b array.Builder, v gjson.Result) bool {
	if !v.IsBool() {
		return false
	}
	b.(*array.BooleanBuilder).Append(v.Bool())
	return true
}
