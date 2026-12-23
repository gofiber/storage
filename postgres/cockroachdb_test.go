package postgres

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tccockroachdb "github.com/testcontainers/testcontainers-go/modules/cockroachdb"
)

const (
	cockroachdbImage              = "cockroachdb/cockroach:latest-v26.2"
	cockroachdbImageEnvVar string = "TEST_COCKROACHDB_IMAGE"
	cockroachdbDatabase    string = "fiber"
)

// newCockroachDBTestConfig starts a CockroachDB container and returns a Config.
// CockroachDB is wire-compatible with PostgreSQL and works with this driver as-is.
func newCockroachDBTestConfig(t testing.TB) Config {
	t.Helper()

	ctx := context.Background()

	img := cockroachdbImage
	if imgFromEnv := os.Getenv(cockroachdbImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}

	c, err := tccockroachdb.Run(ctx, img,
		tccockroachdb.WithDatabase(cockroachdbDatabase),
		tccockroachdb.WithInsecure(),
	)
	require.NoError(t, err)
	testcontainers.CleanupContainer(t, c)

	dsn, err := c.ConnectionString(ctx)
	require.NoError(t, err)

	return Config{
		ConnectionURI: dsn,
		Reset:         true,
	}
}

func Test_CockroachDB_Set(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(t, err)
}

func Test_CockroachDB_Set_Override(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(t, err)
	err = testStore.Set("john", []byte("doe"), 0)
	require.NoError(t, err)
}

func Test_CockroachDB_Set_Table_Named_Excluded(t *testing.T) {
	cfg := newCockroachDBTestConfig(t)
	cfg.Table = "excluded"
	testStore := New(cfg)
	defer testStore.Close()

	require.NoError(t, testStore.Set("john", []byte("doe"), 0))
	require.NoError(t, testStore.Set("john", []byte("roe"), 0))

	val, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("roe"), val)
}

func Test_CockroachDB_Get(t *testing.T) {
	val := []byte("doe")

	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	err := testStore.Set("john", val, 0)
	require.NoError(t, err)

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_CockroachDB_Set_Expiration(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	err := testStore.Set("john", []byte("doe"), 1*time.Second)
	require.NoError(t, err)

	// The deadline is stored in whole seconds and rounded up, so the entry may outlive it by one.
	deadline := time.Now().Add(4 * time.Second)
	for {
		result, err := testStore.Get("john")
		require.NoError(t, err)
		require.False(t, time.Now().After(deadline), "key should have expired")
		if len(result) == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func Test_CockroachDB_Get_NotExist(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_CockroachDB_Delete(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(t, err)

	err = testStore.Delete("john")
	require.NoError(t, err)

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_CockroachDB_Reset(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	err := testStore.Set("john1", []byte("doe"), 0)
	require.NoError(t, err)
	err = testStore.Set("john2", []byte("doe"), 0)
	require.NoError(t, err)

	err = testStore.Reset()
	require.NoError(t, err)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_CockroachDB_GC(t *testing.T) {
	testVal := []byte("doe")

	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	err := testStore.Set("john", testVal, time.Nanosecond)
	require.NoError(t, err)

	// The deadline rounds up to a whole second, so collect as of a moment safely past it.
	testStore.gc(context.Background(), time.Now().Add(2*time.Second))

	row := testStore.db.QueryRow(context.Background(), testStore.sqlSelect, "john")
	err = row.Scan(nil, nil)
	require.Equal(t, pgx.ErrNoRows, err)

	err = testStore.Set("john", testVal, 0)
	require.NoError(t, err)

	testStore.gc(context.Background(), time.Now())
	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, testVal, result)
}

func Test_CockroachDB_Conn(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	defer testStore.Close()

	require.NotNil(t, testStore.Conn())
}

func Test_CockroachDB_Close(t *testing.T) {
	testStore := New(newCockroachDBTestConfig(t))
	require.NoError(t, testStore.Close())
}
