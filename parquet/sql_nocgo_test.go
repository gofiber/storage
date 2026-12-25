//go:build !cgo

package parquet

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_Parquet_SQL_NeedsCgo(t *testing.T) {
	s := openTest(t, Config{})
	require.NoError(t, s.Set("a", []byte("1"), 0))
	require.ErrorContains(t, s.Conn().Ping(), "requires cgo")
	_, err := s.QueryArrow(t.Context(), "SELECT 1")
	require.ErrorContains(t, err, "requires cgo")
	require.Equal(t, "1", get(t, s, "a"))
	require.NoError(t, s.Close())
}
