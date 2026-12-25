package parquet

import (
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/stretchr/testify/require"
)

// describe lists a schema's names and types; a "?" marks a column that can be null.
func describe(s *arrow.Schema) string {
	var out []string
	for _, f := range s.Fields() {
		null := ""
		if f.Nullable {
			null = "?"
		}
		out = append(out, f.Name+" "+f.Type.String()+null)
	}
	return strings.Join(out, ", ")
}

func Test_Parquet_BuiltInColumns(t *testing.T) {
	cols := fileColumns([]Column{{Name: "n", Path: "n", Type: Int}})
	schema := schemaOf(cols)
	require.Equal(t, "key utf8, value binary, size int64, created_at timestamp[us, tz=UTC], expires_at timestamp[us, tz=UTC]?, key_bytes binary?, n int64?", describe(schema))
	require.Equal(t, "key utf8, value binary, size int64, created_at timestamp[us, tz=UTC], expires_at timestamp[us, tz=UTC]?, n int64?",
		describe(schemaOf(tableColumns([]Column{{Name: "n", Path: "n", Type: Int}}))), "SQL does not show key_bytes")
	require.False(t, schemaOf(tableColumns([]Column{{Name: "n", Path: "n", Type: Int}})).HasMetadata())

	rec := buildBatch(schema, cols, []row{
		{key: "a", entry: entry{value: []byte(`{"n":1}`), created: 1_000, expires: 2_000}},
		{key: "b\xff", entry: entry{value: []byte{0, 255}, created: 3_000}},
	})
	defer rec.Release()
	require.Equal(t, "a", rec.Column(0).(*array.String).Value(0))
	require.Equal(t, "b\uFFFD", rec.Column(0).(*array.String).Value(1), "text must be valid UTF-8, or a query that reads it fails")
	require.Equal(t, []byte{0, 255}, rec.Column(1).(*array.Binary).Value(1))
	require.Equal(t, []int64{7, 2}, rec.Column(2).(*array.Int64).Int64Values())
	require.Equal(t, arrow.Timestamp(1_000), rec.Column(3).(*array.Timestamp).Value(0))
	require.Equal(t, arrow.Timestamp(2_000), rec.Column(4).(*array.Timestamp).Value(0))
	require.True(t, rec.Column(4).IsNull(1), "never expires")
	require.True(t, rec.Column(5).IsNull(0))
	require.Equal(t, "b\xff", string(rec.Column(5).(*array.Binary).Value(1)), "the exact key")
	require.Equal(t, int64(1), rec.Column(6).(*array.Int64).Value(0))
	require.True(t, rec.Column(6).IsNull(1))
}

func Test_Parquet_JSONColumns(t *testing.T) {
	cols := tableColumns([]Column{
		{Name: "status", Path: "status"}, {Name: "total", Path: "total", Type: Int}, {Name: "price", Path: "total", Type: Float},
		{Name: "paid", Path: "paid", Type: Bool}, {Name: "country", Path: "customer.country"}, {Name: "first", Path: "tags.0"}, {Name: "odd", Path: "a*b"},
	})[5:]
	schema := schemaOf(cols)
	for value, want := range map[string]string{
		`{"status":"paid","total":45.0,"paid":true,"customer":{"country":"ES"},"tags":["x"],"a*b":"star"}`: "paid 45 45 true ES - star",
		` {"status":7,"total":45.5,"paid":"true","customer":"ES","tags":{"0":"zero"},"axb":"x"}`:           "- - 45.5 - - zero -",
		`{"status":"1st","status":"2nd","customer":"ES","customer":{"country":"FR"}}`:                      "1st - - - FR - -",
		`{"total":9007199254740993}`:     "- 9007199254740993 9.007199254740992e+15 - - - -",
		`{"total":-9223372036854775808}`: "- -9223372036854775808 -9.223372036854776e+18 - - - -",
		`{"total":9223372036854775808}`:  "- - 9.223372036854776e+18 - - - -",
		`{"total":-9223372036854775809}`: "- - -9.223372036854776e+18 - - - -",
		`{"total":1e3,"paid":false}`:     "- 1000 1000 false - - -",
		`{"total":1e400}`:                "- - - - - - -",
		`{"total":"45","status":null}`:   "- - - - - - -",
		"{\"status\":\"a\xff\"}":         "a\uFFFD - - - - - -",
		`{"status":"x"} trailing`:        "- - - - - - -",
		`[{"status":"x"}]`:               "- - - - - - -",
		`"status"`:                       "- - - - - - -",
		`plain`:                          "- - - - - - -",
	} {
		rec := buildBatch(schema, cols, []row{{key: "k", entry: entry{value: []byte(value)}}})
		var got []string
		for i := range int(rec.NumCols()) {
			got = append(got, strings.ReplaceAll(rec.Column(i).ValueStr(0), array.NullValueStr, "-"))
		}
		require.Equal(t, want, strings.Join(got, " "), value)
		rec.Release()
	}
}

func Test_Parquet_JSONNesting(t *testing.T) {
	cols := tableColumns([]Column{{Name: "status", Path: "status"}})[5:]
	schema := schemaOf(cols)
	status := func(value string) string {
		rec := buildBatch(schema, cols, []row{{key: "k", entry: entry{value: []byte(value)}}})
		defer rec.Release()
		return strings.ReplaceAll(rec.Column(0).ValueStr(0), array.NullValueStr, "-")
	}
	// A check that recurses once for each level would overflow the stack, which ends the process.
	require.Equal(t, "-", status(`{"status":"x","a":`+strings.Repeat("[", 8<<20)))
	require.Equal(t, "x", status(`{"a":`+strings.Repeat("[", 9_000)+strings.Repeat("]", 9_000)+`,"status":"x"}`))

	// The limit counts the object itself as a level.
	deep := func(levels int) string {
		return `{"status":"x","a":` + strings.Repeat("[", levels-1) + strings.Repeat("]", levels-1) + "}"
	}
	require.Equal(t, "x", status(deep(10_000)))
	require.Equal(t, "-", status(deep(10_001)))
}

func Test_Parquet_WholeNumbers(t *testing.T) {
	cols := tableColumns([]Column{{Name: "n", Path: "n", Type: Int}})[5:]
	schema := schemaOf(cols)
	for number, want := range map[string]string{
		// A float64 would turn each of these into another number.
		"9007199254740993.0":     "9007199254740993",
		"1.0000000000000000001":  "-",
		"-9223372036854775809.0": "-",
		"9223372036854775807.0":  "9223372036854775807",
		"-9223372036854775808.0": "-9223372036854775808",
		"9223372036854775808.0":  "-",

		"1e3":    "1000",
		"1e+16":  "10000000000000000",
		"1E3":    "1000",
		"1.5e1":  "15",
		"-15e-1": "-",
		"1.25e1": "-",
		"100e-2": "1",
		"0.01e2": "1",
		"1e18":   "1000000000000000000",
		"1e19":   "-",
		"0.0":    "0",
		"-0.0":   "0",

		// Exponents far beyond any number of digits, and beyond an int.
		"0e999999999":              "0",
		"1e999999999":              "-",
		"1e-999999999":             "-",
		"0e99999999999999999999":   "0",
		"1e99999999999999999999":   "-",
		"1e-99999999999999999999":  "-",
		"100e-9223372036854775808": "-",
		"1e9223372036854775807":    "-",
	} {
		rec := buildBatch(schema, cols, []row{{key: "k", entry: entry{value: []byte(`{"n":` + number + `}`)}}})
		require.Equal(t, want, strings.ReplaceAll(rec.Column(0).ValueStr(0), array.NullValueStr, "-"), number)
		rec.Release()
	}
}

func Test_Parquet_BatchSize(t *testing.T) {
	big := make([]byte, 100<<20)
	rows := func(n, size int) []row {
		out := make([]row, n)
		for i := range out {
			out[i].value = big[:size]
		}
		return out
	}
	for _, tc := range []struct{ rows, size, want int }{
		{10_000, 1, 8192}, {3, 1, 3}, {0, 1, 0},
		{5, 3 << 20, 2},   // a third value of 3 MB would pass 8 MB
		{5, 100 << 20, 1}, // always at least one
	} {
		n, size := fits(rows(tc.rows, tc.size))
		require.Equal(t, tc.want, n)
		require.Equal(t, tc.want*tc.size, size)
	}

	// Counting rows needs no columns.
	rec := buildBatch(schemaOf(nil), nil, rows(7, 1))
	defer rec.Release()
	require.Equal(t, int64(7), rec.NumRows())
}
