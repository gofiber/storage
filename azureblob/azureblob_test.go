package azureblob

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/azure/azurite"
)

const (
	// azuriteImage is the default image used for running azurite in tests.
	azuriteImage       = "mcr.microsoft.com/azure-storage/azurite:latest"
	azuriteImageEnvVar = "TEST_AZURITE_IMAGE"
)

func newTestConfig(t testing.TB) Config {
	t.Helper()

	img := azuriteImage
	if imgFromEnv := os.Getenv(azuriteImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}

	ctx := context.Background()

	// Allow newer azblob SDK API versions than the Azurite image natively
	// supports; otherwise requests fail with InvalidHeaderValue (the API
	// version is not supported by Azurite).
	c, err := azurite.Run(ctx, img, testcontainers.WithCmdArgs("--skipApiVersionCheck"))
	testcontainers.CleanupContainer(t, c)
	require.NoError(t, err)

	serviceURL, err := c.BlobServiceURL(ctx)
	require.NoError(t, err)

	return Config{
		Account:   azurite.AccountName,
		Container: "test",
		Endpoint:  serviceURL + "/" + azurite.AccountName,
		Credentials: Credentials{
			Account: azurite.AccountName,
			Key:     azurite.AccountKey,
		},
		Reset: true,
	}
}

func newTestStore(t testing.TB) *Storage {
	t.Helper()
	return New(newTestConfig(t))
}

func Test_AzureBlob_NewWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := NewWithContext(context.Background(), newTestConfig(t))
	require.NotNil(t, testStore)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_AzureBlob_Get(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_AzureBlob_GetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := testStore.GetWithContext(ctx, key)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, len(result))
}

func Test_AzureBlob_Set(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_AzureBlob_SetWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := testStore.SetWithContext(ctx, key, val, 0)
	require.ErrorIs(t, err, context.Canceled)
}

func Test_AzureBlob_Delete(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Delete(key)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Nil(t, result)
}

func Test_AzureBlob_DeleteWithContext(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = testStore.DeleteWithContext(ctx, key)
	require.ErrorIs(t, err, context.Canceled)

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_AzureBlob_Override(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)

	err = testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_AzureBlob_BackslashKey_KeepsForwardSlashEntry(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("docs/intro", []byte("page"), 0))

	// The service names the blob of a backslash key with a forward slash, so the write must not happen.
	require.ErrorIs(t, testStore.Set(`docs\intro`, []byte("other"), 0), ErrInvalidKey)
	result, err := testStore.Get(`docs\intro`)
	require.NoError(t, err)
	require.Nil(t, result)
	require.NoError(t, testStore.Delete(`docs\intro`))

	result, err = testStore.Get("docs/intro")
	require.NoError(t, err)
	require.Equal(t, []byte("page"), result)
}

func Test_AzureBlob_Get_NotExist(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Nil(t, result)
}

func Test_AzureBlob_Delete_NotExist(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Delete("notexist"))
}

func Test_AzureBlob_Set_Expiration(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("john", []byte("doe"), time.Second))
	require.NoError(t, testStore.Set("jane", []byte("roe"), time.Second))
	require.NoError(t, testStore.Set("jane", []byte("roe"), 0))

	result, err := testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	require.Eventually(t, func() bool {
		result, err := testStore.Get("john")
		return err == nil && result == nil
	}, 3*time.Second, 100*time.Millisecond, "key should expire")

	result, err = testStore.Get("jane")
	require.NoError(t, err)
	require.Equal(t, []byte("roe"), result)

	// right after a full second, a truncated sub-second deadline would already be past
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	require.NoError(t, testStore.Set("short", []byte("v"), 500*time.Millisecond))
	result, err = testStore.Get("short")
	require.NoError(t, err)
	require.Equal(t, []byte("v"), result)
}

func Test_AzureBlob_Reset(t *testing.T) {
	val := []byte("doe")

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("john1", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john2", val, 0)
	require.NoError(t, err)

	err = testStore.Reset()
	require.NoError(t, err)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Nil(t, result)

	result, err = testStore.Get("john2")
	require.NoError(t, err)
	require.Nil(t, result)
}

func Test_AzureBlob_Conn(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.True(t, testStore.Conn() != nil)
}

func Test_AzureBlob_ResetWithContext(t *testing.T) {
	val := []byte("doe")

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("john1", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john2", val, 0)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = testStore.ResetWithContext(ctx)
	require.ErrorIs(t, err, context.Canceled)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Equal(t, val, result)

	result, err = testStore.Get("john2")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_AzureBlob_Close(t *testing.T) {
	testStore := newTestStore(t)
	require.NoError(t, testStore.Close())
}

func Benchmark_AzureBlob_Set(b *testing.B) {
	testStore := newTestStore(b)
	defer testStore.Close()

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		err = testStore.Set("john", []byte("doe"), 0)
	}

	require.NoError(b, err)
}

func Benchmark_AzureBlob_Get(b *testing.B) {
	testStore := newTestStore(b)
	defer testStore.Close()

	err := testStore.Set("john", []byte("doe"), 0)
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err = testStore.Get("john")
	}

	require.NoError(b, err)
}

func Benchmark_AzureBlob_SetAndDelete(b *testing.B) {
	testStore := newTestStore(b)
	defer testStore.Close()

	b.ReportAllocs()
	b.ResetTimer()

	var err error
	for i := 0; i < b.N; i++ {
		_ = testStore.Set("john", []byte("doe"), 0)
		err = testStore.Delete("john")
	}

	require.NoError(b, err)
}

func Test_AzureBlob_NewFromConnection(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close()

	testStore := NewFromConnection(owner.Conn(), Config{Container: "existing"})
	require.Same(t, owner.Conn(), testStore.Conn())

	var (
		key = "john"
		val = []byte("doe")
	)

	require.NoError(t, testStore.Set(key, val, 0))

	result, err := testStore.Get(key)
	require.NoError(t, err)
	require.Equal(t, val, result)

	// The client is the caller's, so closing this storage must leave it usable.
	require.NoError(t, testStore.Close())
	require.NoError(t, owner.Set(key, val, 0))
}

func Test_AzureBlob_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

func Test_AzureBlob_ConfigureFromConnection(t *testing.T) {
	cfg := configureFromConnection(Config{Container: "existing", RequestTimeout: time.Second})
	require.Equal(t, "existing", cfg.Container)
	require.Equal(t, time.Second, cfg.RequestTimeout)

	require.Panics(t, func() {
		configureFromConnection(Config{})
	})
	require.Panics(t, func() {
		configureFromConnection()
	})
}

const fakeAccount = "fakeaccount"

// fakeKey is a syntactically valid (base64) shared key; the fake servers below never verify it.
var fakeKey = base64.StdEncoding.EncodeToString([]byte("fake-shared-key"))

// newFakeClient returns an azblob client for endpoint that never retries, so error
// responses and connection failures surface immediately.
func newFakeClient(t testing.TB, endpoint string) *azblob.Client {
	t.Helper()

	cred, err := azblob.NewSharedKeyCredential(fakeAccount, fakeKey)
	require.NoError(t, err)

	var opts azblob.ClientOptions
	opts.Retry.MaxRetries = -1

	client, err := azblob.NewClientWithSharedKeyCredential(endpoint+"/"+fakeAccount, cred, &opts)
	require.NoError(t, err)

	return client
}

// newFakeServerClient starts an httptest server using handler, closed when the test ends, and
// returns a client for it.
func newFakeServerClient(t testing.TB, handler http.HandlerFunc) *azblob.Client {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return newFakeClient(t, srv.URL)
}

// writeBlobError writes an Azure Storage style error response.
func writeBlobError(w http.ResponseWriter, status int, code bloberror.Code) {
	w.Header().Set("x-ms-error-code", string(code))
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

// writeBlobList writes a list-blobs response holding the named blobs.
func writeBlobList(w http.ResponseWriter, names ...string) {
	blobs := make([]string, len(names))
	for i, name := range names {
		blobs[i] = "<Blob><Name>" + name + "</Name><Properties/></Blob>"
	}

	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>`+
		`<EnumerationResults ServiceEndpoint="http://x/" ContainerName="fake"><Blobs>%s</Blobs><NextMarker/></EnumerationResults>`, strings.Join(blobs, ""))
}

// newFakeStore returns a storage bound to a "fake" container on a fake server using handler.
// The container-creation request is answered with 201 by a wrapper handler, so handler only
// sees the requests issued by the test itself.
func newFakeStore(t testing.TB, handler http.HandlerFunc) *Storage {
	t.Helper()

	client := newFakeServerClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Query().Get("restype") == "container" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		handler(w, r)
	})

	return NewFromConnection(client, Config{Container: "fake"})
}

// closedEndpoint returns the URL of a listener that has been closed, so connections are refused.
func closedEndpoint(t testing.TB) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())

	return "http://" + addr
}

// recoverPanic runs f and returns what it panicked with as an error, or nil if f did not panic.
func recoverPanic(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	f()

	return nil
}

func Test_AzureBlob_Configure_Default(t *testing.T) {
	require.Equal(t, ConfigDefault, configure())
}

func Test_AzureBlob_Configure_DefaultEndpoint(t *testing.T) {
	cfg := configure(Config{
		Account:     "acct",
		Container:   "box",
		Credentials: Credentials{Account: "acct", Key: fakeKey},
	})
	require.Equal(t, "https://acct.blob.core.windows.net", cfg.Endpoint)

	cfg = configure(Config{
		Account:     "acct",
		Container:   "box",
		Endpoint:    "http://localhost:1234/acct",
		Credentials: Credentials{Account: "acct", Key: fakeKey},
	})
	require.Equal(t, "http://localhost:1234/acct", cfg.Endpoint)
}

func Test_AzureBlob_ValidateConfig(t *testing.T) {
	valid := Config{
		Account:     "acct",
		Container:   "box",
		Credentials: Credentials{Account: "acct", Key: "key"},
	}

	ok, err := validateConfig(valid)
	require.NoError(t, err)
	require.True(t, ok)

	tests := []struct {
		name   string
		mutate func(*Config)
		errMsg string
	}{
		{"missing credential account", func(c *Config) { c.Credentials.Account = "" }, "credentials must not be empty"},
		{"missing credential key", func(c *Config) { c.Credentials.Key = "" }, "credentials must not be empty"},
		{"missing account", func(c *Config) { c.Account = "" }, "invalid account information provided"},
		{"missing container", func(c *Config) { c.Container = "" }, "invalid account information provided"},
		{"account mismatch", func(c *Config) { c.Credentials.Account = "other" }, "account configuration mismatch"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.mutate(&cfg)

			ok, err := validateConfig(cfg)
			require.False(t, ok)
			require.EqualError(t, err, tc.errMsg)

			// configure must reject the same config by panicking with the error message;
			// the wording around it is not part of the contract.
			require.ErrorContains(t, recoverPanic(func() { configure(cfg) }), tc.errMsg)
		})
	}
}

func Test_AzureBlob_HandleError(t *testing.T) {
	require.NotPanics(t, func() { handleError(nil) })
	require.ErrorContains(t, recoverPanic(func() { handleError(fmt.Errorf("boom")) }), "boom")
}

func Test_AzureBlob_New_InvalidKey(t *testing.T) {
	// The shared key must be base64; anything else is rejected before any request is made.
	require.ErrorContains(t, recoverPanic(func() {
		New(Config{
			Account:     fakeAccount,
			Container:   "box",
			Endpoint:    closedEndpoint(t),
			Credentials: Credentials{Account: fakeAccount, Key: "not base64!!"},
		})
	}), "base64")
}

// Close releases the idle connections of the client New made, instead of leaving them open until they time out.
func Test_AzureBlob_Close_Releases_Idle_Connections(t *testing.T) {
	closed := make(chan struct{}, 16)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.Header().Set("x-ms-error-code", string(bloberror.BlobNotFound))
		w.WriteHeader(http.StatusNotFound)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	srv.Start()
	defer srv.Close()

	store := New(Config{
		Account:     fakeAccount,
		Container:   "box",
		Endpoint:    srv.URL + "/" + fakeAccount,
		Credentials: Credentials{Account: fakeAccount, Key: fakeKey},
	})
	val, err := store.Get("john")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, store.Close())
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle connection is still open after Close")
	}
}

func Test_AzureBlob_New_InvalidEndpoint(t *testing.T) {
	// The client accepts an endpoint that is not a URL; creating the container on it fails.
	require.Panics(t, func() {
		New(Config{
			Account:     fakeAccount,
			Container:   "box",
			Endpoint:    "http://[::1",
			Credentials: Credentials{Account: fakeAccount, Key: fakeKey},
		})
	})
}

func Test_AzureBlob_NewWithContext_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// The server would accept the container, so only the cancelled context can abort its
	// creation, which is a fatal config error.
	endpoint := newFakeServerClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}).URL()

	require.Panics(t, func() {
		NewWithContext(ctx, Config{
			Account:     fakeAccount,
			Container:   "box",
			Endpoint:    endpoint,
			Credentials: Credentials{Account: fakeAccount, Key: fakeKey},
		})
	})
}

func Test_AzureBlob_NewFromConnection_Unreachable(t *testing.T) {
	client := newFakeClient(t, closedEndpoint(t))

	require.Panics(t, func() {
		NewFromConnection(client, Config{Container: "box"})
	})
}

func Test_AzureBlob_NewFromConnection_CreateContainerRejected(t *testing.T) {
	client := newFakeServerClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeBlobError(w, http.StatusForbidden, bloberror.AuthenticationFailed)
	})

	require.Panics(t, func() {
		NewFromConnection(client, Config{Container: "box"})
	})
}

func Test_AzureBlob_NewFromConnection_ContainerAlreadyExists(t *testing.T) {
	var puts atomic.Int32

	client := newFakeServerClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
		}
		writeBlobError(w, http.StatusConflict, bloberror.ContainerAlreadyExists)
	})

	var store *Storage
	require.NotPanics(t, func() {
		store = NewFromConnection(client, Config{Container: "box", RequestTimeout: time.Second})
	})
	require.NotNil(t, store)
	require.Equal(t, "box", store.container)
	require.Equal(t, time.Second, store.requestTimeout)
	require.Same(t, client, store.Conn())
	require.EqualValues(t, 1, puts.Load())
}

func Test_AzureBlob_NewFromConnection_ResetFails(t *testing.T) {
	client := newFakeServerClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusCreated)
			return
		}
		// Listing the blobs to reset fails.
		writeBlobError(w, http.StatusInternalServerError, bloberror.InternalError)
	})

	require.Panics(t, func() {
		NewFromConnection(client, Config{Container: "box", Reset: true})
	})

	// Without Reset the very same server is fine.
	require.NotPanics(t, func() {
		NewFromConnection(client, Config{Container: "box"})
	})
}

func Test_AzureBlob_EmptyKey(t *testing.T) {
	var requests atomic.Int32

	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		writeBlobError(w, http.StatusInternalServerError, bloberror.InternalError)
	})

	val, err := store.Get("")
	require.NoError(t, err)
	require.Nil(t, val)

	require.NoError(t, store.Set("", []byte("doe"), 0))
	require.NoError(t, store.Delete(""))

	ctx := context.Background()
	val, err = store.GetWithContext(ctx, "")
	require.NoError(t, err)
	require.Nil(t, val)
	require.NoError(t, store.SetWithContext(ctx, "", []byte("doe"), 0))
	require.NoError(t, store.DeleteWithContext(ctx, ""))

	// Empty keys are short-circuited before any request is sent.
	require.Zero(t, requests.Load())
}

func Test_AzureBlob_BackslashKey(t *testing.T) {
	var requests atomic.Int32

	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusCreated)
	})

	// The service stores a backslash as a forward slash, so each of these would share the blob of another key.
	ctx := context.Background()
	for _, key := range []string{`docs\intro`, `\docs/intro`, `docs/intro\`, `\`} {
		val, err := store.Get(key)
		require.NoError(t, err)
		require.Nil(t, val)
		require.ErrorIs(t, store.Set(key, []byte("doe"), 0), ErrInvalidKey)
		require.NoError(t, store.Delete(key))

		val, err = store.GetWithContext(ctx, key)
		require.NoError(t, err)
		require.Nil(t, val)
		require.ErrorIs(t, store.SetWithContext(ctx, key, []byte("doe"), 0), ErrInvalidKey)
		require.NoError(t, store.DeleteWithContext(ctx, key))
	}

	// Such keys are refused before any request is sent.
	require.Zero(t, requests.Load())

	// The forward-slash key is still stored.
	require.NoError(t, store.Set("docs/intro", []byte("doe"), 0))
	require.EqualValues(t, 1, requests.Load())
}

// A burst of calls must not close the connections it opened, or the next one dials them anew.
func Test_AzureBlob_Concurrency_ReusesConnections(t *testing.T) {
	const (
		callers = 64
		bursts  = 10
	)

	// A stand-in for the blob service that answers a burst of gets only once all of it has arrived.
	var (
		accepted atomic.Int64
		arrived  sync.WaitGroup
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the container New creates
		if r.URL.Query().Get("restype") == "container" {
			w.WriteHeader(http.StatusCreated)
			return
		}

		arrived.Done()
		arrived.Wait()
		_, _ = io.WriteString(w, "doe")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	store := New(Config{
		Account:     fakeAccount,
		Container:   "fake",
		Endpoint:    srv.URL + "/" + fakeAccount,
		Credentials: Credentials{Account: fakeAccount, Key: fakeKey},
	})
	defer store.Close()

	for range bursts {
		arrived.Add(callers)

		var wg sync.WaitGroup
		for range callers {
			wg.Go(func() {
				result, err := store.Get("john")
				assert.NoError(t, err)
				assert.Equal(t, []byte("doe"), result)
			})
		}
		wg.Wait()
	}

	// net/http may dial anew while a connection is on its way back into the pool, but not for every call of a burst.
	require.LessOrEqual(t, accepted.Load(), int64(2*callers))
}

func Test_AzureBlob_RequestContext(t *testing.T) {
	store := &Storage{}

	ctx, cancel := store.requestContext()
	defer cancel()
	_, hasDeadline := ctx.Deadline()
	require.False(t, hasDeadline)
	require.NoError(t, ctx.Err())

	store.requestTimeout = time.Hour
	ctx, cancel = store.requestContext()
	deadline, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
	require.WithinDuration(t, time.Now().Add(time.Hour), deadline, time.Minute)

	cancel()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

func Test_AzureBlob_RequestTimeout(t *testing.T) {
	release := make(chan struct{})

	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	store.requestTimeout = 50 * time.Millisecond
	// Registered after the server's cleanup so it runs first and unblocks any pending handler.
	t.Cleanup(func() { close(release) })

	_, err := store.Get("john")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	err = store.Set("john", []byte("doe"), 0)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	err = store.Delete("john")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	err = store.Reset()
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func Test_AzureBlob_ServerErrors(t *testing.T) {
	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		writeBlobError(w, http.StatusForbidden, bloberror.AuthorizationFailure)
	})

	val, err := store.Get("forbidden")
	require.True(t, bloberror.HasCode(err, bloberror.AuthorizationFailure))
	require.Empty(t, val)

	err = store.Set("john", []byte("doe"), 0)
	require.True(t, bloberror.HasCode(err, bloberror.AuthorizationFailure))

	err = store.Delete("john")
	require.True(t, bloberror.HasCode(err, bloberror.AuthorizationFailure))

	err = store.Reset()
	require.True(t, bloberror.HasCode(err, bloberror.AuthorizationFailure))
}

func Test_AzureBlob_Get_TruncatedBody(t *testing.T) {
	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("abc"))
		w.(http.Flusher).Flush()
		// Abort the connection before the announced body has been sent.
		panic(http.ErrAbortHandler)
	})

	val, err := store.Get("john")
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.LessOrEqual(t, len(val), 3)
}

func Test_AzureBlob_Reset_DeleteFails(t *testing.T) {
	var deletes atomic.Int32

	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeBlobList(w, "john1", "john2")
		case http.MethodDelete:
			deletes.Add(1)
			writeBlobError(w, http.StatusForbidden, bloberror.AuthorizationFailure)
		}
	})

	err := store.Reset()
	require.True(t, bloberror.HasCode(err, bloberror.AuthorizationFailure))

	// The first failed delete aborts the reset.
	require.EqualValues(t, 1, deletes.Load())
}

func Test_AzureBlob_Reset_BlobAlreadyGone(t *testing.T) {
	var deletes atomic.Int32

	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeBlobList(w, "john1", "john2")
		case http.MethodDelete:
			deletes.Add(1)
			writeBlobError(w, http.StatusNotFound, bloberror.BlobNotFound)
		}
	})

	// Blobs removed between listing and deleting are not an error.
	require.NoError(t, store.Reset())
	require.EqualValues(t, 2, deletes.Load())
}

func Test_AzureBlob_Reset_DeletesAllListed(t *testing.T) {
	var deleted []string

	store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeBlobList(w, "john1", "john2")
		case http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
		}
	})

	require.NoError(t, store.Reset())
	require.Equal(t, []string{"/" + fakeAccount + "/fake/john1", "/" + fakeAccount + "/fake/john2"}, deleted)
}

func Test_AzureBlob_Errors_OmitURL(t *testing.T) {
	const key = "secret-session-id"

	// The request URL names the account, the container and the key.
	requireNoURL := func(t *testing.T, err error) {
		t.Helper()

		require.Error(t, err)
		require.NotContains(t, err.Error(), key)
		require.NotContains(t, err.Error(), fakeAccount)
		require.NotContains(t, err.Error(), "://")
	}

	t.Run("service error", func(t *testing.T) {
		store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
			// Like Azure's AuthenticationErrorDetail, the body quotes the resource.
			w.Header().Set("x-ms-error-code", string(bloberror.AuthenticationFailed))
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><Error><Code>AuthenticationFailed</Code><Message>%s</Message></Error>`, r.URL.Path)
		})

		_, getErr := store.Get(key)
		for _, err := range []error{getErr, store.Set(key, []byte("doe"), 0), store.Delete(key), store.Reset()} {
			requireNoURL(t, err)
			require.ErrorContains(t, err, "403 AuthenticationFailed")
			// The client's error is still there for callers that inspect it.
			require.True(t, bloberror.HasCode(err, bloberror.AuthenticationFailed))
		}
	})

	t.Run("service error without code", func(t *testing.T) {
		store := newFakeStore(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		})

		_, err := store.Get(key)
		requireNoURL(t, err)
		require.EqualError(t, err, "azureblob: get failed: 502 Bad Gateway")
	})

	t.Run("transport error", func(t *testing.T) {
		store := &Storage{client: newFakeClient(t, closedEndpoint(t)), container: "fake"}

		_, getErr := store.Get(key)
		for _, err := range []error{getErr, store.Set(key, []byte("doe"), 0), store.Delete(key), store.Reset()} {
			requireNoURL(t, err)
			require.ErrorContains(t, err, "connection refused")

			var urlErr *url.Error
			require.ErrorAs(t, err, &urlErr)
		}
	})

	t.Run("lookup error", func(t *testing.T) {
		// With the default endpoint the account is part of the host name.
		host := fakeAccount + ".blob.core.windows.net"
		dnsErr := &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}

		err := withoutURL("get", &url.Error{
			Op:  "Get",
			URL: "https://" + host + "/fake/" + key,
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: dnsErr},
		})
		requireNoURL(t, err)
		require.EqualError(t, err, "azureblob: get failed: lookup: no such host")
		require.ErrorIs(t, err, dnsErr)
	})

	t.Run("certificate host error", func(t *testing.T) {
		// A certificate for another name quotes the host the client asked for, which holds the account.
		host := fakeAccount + ".blob.core.windows.net"
		hostErr := x509.HostnameError{Certificate: &x509.Certificate{DNSNames: []string{"other.example"}}, Host: host}

		err := withoutURL("get", &url.Error{
			Op:  "Get",
			URL: "https://" + host + "/fake/" + key,
			Err: &tls.CertificateVerificationError{Err: hostErr},
		})
		requireNoURL(t, err)
		require.EqualError(t, err, "azureblob: get failed: tls: the certificate is not valid for the endpoint's host")
		var gotHostErr x509.HostnameError
		require.ErrorAs(t, err, &gotHostErr)
	})

	t.Run("other errors", func(t *testing.T) {
		require.NoError(t, withoutURL("get", nil))
		require.Same(t, io.ErrUnexpectedEOF, withoutURL("get", io.ErrUnexpectedEOF))
	})
}
