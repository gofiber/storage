package parquet

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_Parquet_ConfigDefault(t *testing.T) {
	defer func(old Config) { ConfigDefault = old }(ConfigDefault)
	standard := Config{Path: "./fiber.parquet", FlushInterval: 10 * time.Second, GCInterval: 10 * time.Second, MaxEntrySize: 1 << 20}
	negative := Config{FlushInterval: -1, GCInterval: -1, MaxEntrySize: -1}
	mine := Config{Path: "mine", FlushInterval: 1, GCInterval: 2, MaxEntrySize: 1 << 30}
	tooLarge := mine
	tooLarge.MaxEntrySize++
	require.Equal(t, standard, configDefault())
	require.Equal(t, standard, configDefault(Config{}))
	require.Equal(t, standard, configDefault(negative))
	require.Equal(t, mine, configDefault(mine))
	require.Equal(t, mine, configDefault(tooLarge))

	ConfigDefault = mine
	require.Equal(t, mine, configDefault())
	require.Equal(t, mine, configDefault(Config{}))
	ConfigDefault = negative
	require.Equal(t, standard, configDefault(), "with an interval of 0, New would end the process")

	cols := []Column{{Name: "status"}, {Name: "country", Path: "customer.country", Type: Int}}
	ConfigDefault.Columns = cols
	for _, cfg := range []Config{configDefault(), configDefault(ConfigDefault)} {
		require.Equal(t, []Column{{Name: "status", Path: "status"}, {Name: "country", Path: "customer.country", Type: Int}}, cfg.Columns)
	}
	require.Empty(t, cols[0].Path, "the caller's slice is copied, not changed")
}

func Test_Parquet_CheckColumns(t *testing.T) {
	require.NoError(t, checkColumns([]Column{{Name: "a", Path: "a"}, {Name: "Order No", Path: "x.y", Type: Bool}}))
	for want, cols := range map[string][]Column{
		`column 1 has no name`:                              {{Path: "a"}},
		`column "status" has the name of another column`:    {{Name: "Status", Path: "a"}, {Name: "status", Path: "b"}},
		`column "Key" has the name of another column`:       {{Name: "Key", Path: "a"}},
		`column "key_bytes" has the name of another column`: {{Name: "key_bytes", Path: "a"}},
		`column "a" has an unknown type`:                    {{Name: "a", Path: "a", Type: Bool + 1}},
		`column "a" has an empty part in its path "a..b"`:   {{Name: "a", Path: "a..b"}},
		`column "a\xff" has a name that SQL cannot use`:     {{Name: "a\xff", Path: "a"}},
		`column "a\x00b" has a name that SQL cannot use`:    {{Name: "a\x00b", Path: "a"}},
	} {
		require.ErrorContains(t, checkColumns(cols), want)
	}
}
