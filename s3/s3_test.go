package s3

import (
	"context"
	"encoding/xml"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_S3_Set(t *testing.T) {
	var (
		key = "john"
		val = []byte("doe")
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set(key, val, 0)
	require.NoError(t, err)
}

func Test_S3_SetWithContext(t *testing.T) {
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

func Test_S3_Set_Override(t *testing.T) {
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

func Test_S3_Set_Expiration(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	require.NoError(t, testStore.Set("john", []byte("doe"), time.Second))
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

func Test_S3_Get(t *testing.T) {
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

func Test_S3_GetWithContext(t *testing.T) {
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

func Test_S3_Get_NotExist(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	result, err := testStore.Get("notexist")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_S3_Delete(t *testing.T) {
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
	require.Zero(t, len(result))
}

func Test_S3_DeleteWithContext(t *testing.T) {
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

func Test_S3_Reset(t *testing.T) {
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
	require.Zero(t, len(result))

	result, err = testStore.Get("john2")
	require.NoError(t, err)
	require.Zero(t, len(result))
}

func Test_S3_ResetWithContext(t *testing.T) {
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

func Test_S3_Reset_KeyOutsideXML(t *testing.T) {
	var (
		val  = []byte("doe")
		keys = []string{"john1", "john\x01", "john doe+100%/\u00e9"}
	)

	testStore := newFakeStore(t)
	defer testStore.Close()

	for _, key := range keys {
		require.NoError(t, testStore.Set(key, val, 0))
	}

	err := testStore.Reset()
	require.NoError(t, err)

	for _, key := range keys {
		result, err := testStore.Get(key)
		require.NoError(t, err)
		require.Zero(t, len(result), "key %q", key)
	}
}

// The same against the server, which lists such keys only percent-encoded.
func Test_S3_Reset_KeyOutsideXML_Server(t *testing.T) {
	var (
		val  = []byte("doe")
		keys = []string{"john1", "john\x01", "john doe+100%/\u00e9", "a+b"}
	)

	testStore := newTestStore(t)
	defer testStore.Close()

	for _, key := range keys {
		require.NoError(t, testStore.Set(key, val, 0))
	}

	require.NoError(t, testStore.Reset())

	for _, key := range keys {
		result, err := testStore.Get(key)
		require.NoError(t, err)
		require.Zero(t, len(result), "key %q", key)
	}
}

func Test_S3_Close(t *testing.T) {
	testStore := newTestStore(t)
	require.NoError(t, testStore.Close())
}

func Test_S3_Conn(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()
	require.True(t, testStore.Conn() != nil)
}

func Benchmark_S3_Set(b *testing.B) {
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

func Benchmark_S3_Get(b *testing.B) {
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

func Benchmark_S3_SetAndDelete(b *testing.B) {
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

func Test_S3_NewFromConnection(t *testing.T) {
	owner := newTestStore(t)
	defer owner.Close()

	testStore := NewFromConnection(owner.Conn(), Config{
		Bucket:         bucket,
		RequestTimeout: 3 * time.Second,
	})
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
	require.NoError(t, owner.Set("jane", val, 0))
}

func Test_S3_NewFromConnection_Nil(t *testing.T) {
	require.Panics(t, func() {
		NewFromConnection(nil)
	})
}

// A burst of calls must not close the connections it opened, or the next one dials them anew.
func Test_S3_Concurrency_ReusesConnections(t *testing.T) {
	const (
		callers = 64
		bursts  = 10
	)

	// A stand-in for S3 that answers a burst only once all of it has arrived; counting the connections needs no container.
	var (
		accepted atomic.Int64
		arrived  sync.WaitGroup
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	testStore := newStandInStore(t, srv.URL)

	for range bursts {
		arrived.Add(callers)

		var wg sync.WaitGroup
		for range callers {
			wg.Go(func() {
				result, err := testStore.Get("john")
				assert.NoError(t, err)
				assert.Equal(t, []byte("doe"), result)
			})
		}
		wg.Wait()
	}

	// net/http may dial anew while a connection is on its way back into the pool, but not for every call of a burst.
	require.LessOrEqual(t, accepted.Load(), int64(2*callers))
}

// A multipart upload cut short by the request timeout must be aborted, or its parts stay in the bucket.
func Test_S3_Set_Multipart_Timeout_Aborts(t *testing.T) {
	const uploadID = "upload-1"

	var (
		mu      sync.Mutex
		aborted []string
		stop    = make(chan struct{})
	)

	// A stand-in for S3 whose parts never finish; counting the aborts needs no container.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		query := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && query.Has("uploads"):
			_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>"+uploadID+"</UploadId></InitiateMultipartUploadResult>")
		case r.Method == http.MethodPut && query.Has("uploadId"):
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		case r.Method == http.MethodDelete && query.Has("uploadId"):
			mu.Lock()
			aborted = append(aborted, query.Get("uploadId"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	defer srv.Close()
	defer close(stop)

	testStore := newStandInStore(t, srv.URL, func(cfg *Config) { cfg.RequestTimeout = 200 * time.Millisecond })

	// above the uploader's 5 MiB part size, so both calls go multipart
	val := make([]byte, 6<<20)

	err := testStore.Set("john", val, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	err = testStore.SetWithChecksum("jane", val, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{uploadID, uploadID}, aborted)
}

// S3 answers a batch delete with 200 and lists the objects it kept; Reset and DeleteMany must report them.
func Test_S3_DeleteObjects_PartialFailure(t *testing.T) {
	// An in-process stand-in for S3, as a real one does not refuse a delete on request: it lists two pages
	// of one object each, and refuses the first batch delete it receives.
	var batches atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch {
		case r.Method == http.MethodGet && query.Get("continuation-token") == "":
			_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>true</IsTruncated>"+
				"<NextContinuationToken>next</NextContinuationToken><Contents><Key>john1</Key></Contents></ListBucketResult>")
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>john2</Key></Contents></ListBucketResult>")
		case batches.Add(1) == 1:
			_, _ = io.WriteString(w, "<DeleteResult><Error><Key>john1</Key><Code>SlowDown</Code></Error></DeleteResult>")
		default:
			_, _ = io.WriteString(w, "<DeleteResult><Deleted><Key>john2</Key></Deleted></DeleteResult>")
		}
	}))
	defer srv.Close()

	testStore := newStandInStore(t, srv.URL, func(cfg *Config) { cfg.RequestTimeout = 3 * time.Second })

	err := testStore.Reset()
	require.ErrorContains(t, err, "SlowDown")
	require.NotContains(t, err.Error(), "john1")
	require.EqualValues(t, 2, batches.Load(), "Reset must go on to the second page")

	// Nothing is refused any more.
	require.NoError(t, testStore.Reset())

	batches.Store(0)
	err = testStore.DeleteMany("john1")
	require.ErrorContains(t, err, "SlowDown")
	require.NotContains(t, err.Error(), "john1")
	require.NoError(t, testStore.DeleteMany("john2"))
}

func Test_S3_objectName(t *testing.T) {
	for key, name := range map[string]string{
		"john":       "john",
		"a/b%2Fc/":   "a/b%2Fc/",
		"/john":      "%2Fjohn",
		"//john":     "%2F%2Fjohn",
		"/":          "%2F",
		"%john":      "%25john",
		"%2Fjohn":    "%252Fjohn",
		"/%2Fjohn":   "%2F%252Fjohn",
		"%2F%2Fjohn": "%252F%2Fjohn",
	} {
		require.Equal(t, name, objectName(key), "%q", key)
	}
}

// MinIO drops leading slashes from object names: keys that differ only there must not share an object.
func Test_S3_LeadingSlash(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	keys := []string{"john", "/john", "//john", "%2Fjohn"}
	for _, key := range keys {
		require.NoError(t, testStore.Set(key, []byte("value of "+key), 0))
	}
	for _, key := range keys {
		result, err := testStore.Get(key)
		require.NoError(t, err)
		require.Equal(t, "value of "+key, string(result))
	}

	require.NoError(t, testStore.Delete("/john"))

	result, err := testStore.Get("/john")
	require.NoError(t, err)
	require.Zero(t, len(result))

	result, err = testStore.Get("john")
	require.NoError(t, err)
	require.Equal(t, "value of john", string(result))
}

// Earlier versions used every key as its object's name, so a key such as "%2Fjohn" named the object that "/john"
// maps to now. Such an object carries no marker, and Get does not read it for "/john".
func Test_S3_Get_Ignores_Legacy_Object_Under_Encoded_Name(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	// What an earlier version wrote for Set("%2Fjohn", ...).
	_, err := testStore.Conn().PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("%2Fjohn"), Body: strings.NewReader("legacy"),
	})
	require.NoError(t, err)

	result, err := testStore.Get("/john")
	require.NoError(t, err)
	require.Nil(t, result)

	require.NoError(t, testStore.Set("/john", []byte("doe"), 0))
	result, err = testStore.Get("/john")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)

	require.NoError(t, testStore.SetWithChecksum("/jane", []byte("doe"), nil))
	result, err = testStore.Get("/jane")
	require.NoError(t, err)
	require.Equal(t, []byte("doe"), result)
}

// The same against a stand-in that applies MinIO's rule, for every method that takes a key; it needs no container.
func Test_S3_LeadingSlash_OwnObject(t *testing.T) {
	var mu sync.Mutex
	objects := make(map[string][]byte)
	metadata := make(map[string]http.Header)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		name, isObject := strings.CutPrefix(r.URL.Path, "/"+bucket+"/")
		name = strings.TrimLeft(name, "/")
		switch val, ok := objects[name]; {
		case !isObject && r.Method == http.MethodGet:
			var list struct {
				XMLName  xml.Name `xml:"ListBucketResult"`
				Contents []struct{ Key string }
			}
			for object := range objects {
				list.Contents = append(list.Contents, struct{ Key string }{object})
			}
			_ = xml.NewEncoder(w).Encode(list)
		case !isObject && r.Method == http.MethodPost:
			var batch struct {
				Object []struct{ Key string }
			}
			_ = xml.NewDecoder(r.Body).Decode(&batch)
			for _, object := range batch.Object {
				delete(objects, strings.TrimLeft(object.Key, "/"))
			}
			_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
		case r.Method == http.MethodPut:
			objects[name], _ = io.ReadAll(r.Body)
			metadata[name] = http.Header{}
			for header, values := range r.Header {
				if strings.HasPrefix(header, "X-Amz-Meta-") {
					metadata[name][header] = values
				}
			}
		case r.Method == http.MethodDelete:
			delete(objects, name)
			w.WriteHeader(http.StatusNoContent)
		case ok:
			for header, values := range metadata[name] {
				w.Header()[header] = values
			}
			_, _ = w.Write(val)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		}
	}))
	defer srv.Close()

	testStore := newStandInStore(t, srv.URL)

	keys := []string{"john", "/john", "//john", "%john", "%2Fjohn", "/%2Fjohn", "%2F%2Fjohn"}
	requireOnly := func(want ...string) {
		t.Helper()
		for _, key := range keys {
			val, err := testStore.Get(key)
			require.NoError(t, err)
			if slices.Contains(want, key) {
				require.Equal(t, "value of "+key, string(val))
			} else {
				require.Nil(t, val, key)
			}
		}
	}

	for _, key := range keys {
		require.NoError(t, testStore.Set(key, []byte("value of "+key), 0))
	}
	requireOnly(keys...)

	require.NoError(t, testStore.Delete("/john"))
	requireOnly("john", "//john", "%john", "%2Fjohn", "/%2Fjohn", "%2F%2Fjohn")

	require.NoError(t, testStore.DeleteMany("//john", "%2Fjohn"))
	requireOnly("john", "%john", "/%2Fjohn", "%2F%2Fjohn")

	require.NoError(t, testStore.SetWithChecksum("/john", []byte("value of /john"), nil))
	requireOnly("john", "/john", "%john", "/%2Fjohn", "%2F%2Fjohn")

	// Reset deletes the names it lists, which must not be encoded a second time
	require.NoError(t, testStore.Reset())
	mu.Lock()
	defer mu.Unlock()
	require.Empty(t, objects)
}
