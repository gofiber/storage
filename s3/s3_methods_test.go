package s3

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"
)

func Test_S3_CreateDeleteBucket(t *testing.T) {
	bkt := "test-new-bucket"

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.CreateBucket(bkt)
	require.NoError(t, err)

	err = testStore.DeleteBucket(bkt)
	require.NoError(t, err)
}

func Test_S3_DeleteMany(t *testing.T) {
	val := []byte("doe")

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.Set("john1", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john2", val, 0)
	require.NoError(t, err)

	err = testStore.Set("john3", val, 0)
	require.NoError(t, err)

	err = testStore.DeleteMany("john1", "john2")
	require.NoError(t, err)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Zero(t, len(result))

	result, err = testStore.Get("john2")
	require.NoError(t, err)
	require.Zero(t, len(result))

	result, err = testStore.Get("john3")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

// S3 refuses a DeleteObjects request that names more than 1000 objects, so DeleteMany sends them in batches. Only
// the requests matter here, so a stand-in for S3 is enough.
func Test_S3_DeleteMany_Batches(t *testing.T) {
	var (
		mu      sync.Mutex
		batches []int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		var body struct {
			Objects []struct {
				Key string
			} `xml:"Object"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		batches = append(batches, len(body.Objects))
		mu.Unlock()

		if len(body.Objects) > 1000 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>MalformedXML</Code>`+
				`<Message>The XML you provided was not well-formed or did not validate against our published schema</Message></Error>`)
			return
		}
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`)
	}))
	defer srv.Close()

	testStore := New(Config{
		Bucket:   bucket,
		Endpoint: srv.URL,
		Region:   "us-east-1",
		Credentials: Credentials{
			AccessKey:       minioUser,
			SecretAccessKey: minioPass,
		},
		MaxAttempts: 1,
	})
	defer testStore.Close()

	keys := make([]string, 2500)
	for i := range keys {
		keys[i] = fmt.Sprintf("key%04d", i)
	}
	require.NoError(t, testStore.DeleteMany(keys...))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []int{1000, 1000, 500}, batches)
}

// The same against the server, which refuses more than 1000 objects in one request too: keys in either batch go.
func Test_S3_DeleteMany_Batches_Server(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	keys := make([]string, 1001)
	for i := range keys {
		keys[i] = fmt.Sprintf("many%04d", i)
	}
	stored := []string{keys[0], keys[999], keys[1000]}
	for _, key := range stored {
		require.NoError(t, testStore.Set(key, []byte("doe"), 0))
	}

	require.NoError(t, testStore.DeleteMany(keys...))

	for _, key := range stored {
		result, err := testStore.Get(key)
		require.NoError(t, err)
		require.Zero(t, len(result), "key %q", key)
	}
}

func Test_S3_DeleteMany_KeyOutsideXML(t *testing.T) {
	val := []byte("doe")

	testStore := newFakeStore(t)
	defer testStore.Close()

	// the SDK's XML encoder writes U+FFFD for a character outside XML 1.0
	for _, key := range []string{"john1", "john\x01", "john\ufffd", "john3"} {
		require.NoError(t, testStore.Set(key, val, 0))
	}

	err := testStore.DeleteMany("john1", "john\x01")
	require.NoError(t, err)

	result, err := testStore.Get("john1")
	require.NoError(t, err)
	require.Zero(t, len(result))

	result, err = testStore.Get("john\x01")
	require.NoError(t, err)
	require.Zero(t, len(result))

	result, err = testStore.Get("john\ufffd")
	require.NoError(t, err)
	require.Equal(t, val, result)

	result, err = testStore.Get("john3")
	require.NoError(t, err)
	require.Equal(t, val, result)
}

func Test_S3_SetWithChecksum(t *testing.T) {
	var (
		key = "set-with-checksum"
		val = []byte("doe")
	)

	// Create SHA-256 hash and get checksum.
	sha256Hash := sha256.New()
	sha256Hash.Write(val)
	sha256sum := sha256Hash.Sum(nil)

	checksum := map[types.ChecksumAlgorithm][]byte{
		types.ChecksumAlgorithmSha256: sha256sum,
	}

	testStore := newTestStore(t)
	defer testStore.Close()

	err := testStore.SetWithChecksum(key, val, checksum)
	require.NoError(t, err)

	result, err := testStore.Get(key)
	require.NoError(t, err)

	// Compare value.
	require.Equal(t, result, val)

	// Compare checksum.
	hash2 := sha256.New()
	hash2.Write(result)
	sha256sum2 := hash2.Sum(nil)
	require.Equal(t, sha256sum, sha256sum2)
}

// A checksum of the whole value is only valid on a PutObject, so a value above the uploader's 5 MiB part size
// must not become a multipart upload. Only the requests matter here, so a stand-in for S3 is enough.
func Test_S3_SetWithChecksum_Large(t *testing.T) {
	val := make([]byte, 5<<20+1)
	sum := sha256.Sum256(val)

	var (
		mu       sync.Mutex
		requests []string
		received int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)

		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RawQuery+" "+r.Header.Get("X-Amz-Checksum-Sha256"))
		received += n
		mu.Unlock()

		// CreateMultipartUpload and CompleteMultipartUpload are POST requests.
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	defer srv.Close()

	testStore := New(Config{
		Bucket:   bucket,
		Endpoint: srv.URL,
		Region:   "us-east-1",
		Credentials: Credentials{
			AccessKey:       minioUser,
			SecretAccessKey: minioPass,
		},
		MaxAttempts: 1,
	})
	defer testStore.Close()

	err := testStore.SetWithChecksum("set-with-checksum-large", val, map[types.ChecksumAlgorithm][]byte{
		types.ChecksumAlgorithmSha256: sum[:],
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"PUT x-id=PutObject " + base64.StdEncoding.EncodeToString(sum[:])}, requests)
	require.Equal(t, int64(len(val)), received)
}

// The same against the server: a checksummed value above the part size is stored and reads back.
func Test_S3_SetWithChecksum_Large_Stored(t *testing.T) {
	testStore := newTestStore(t)
	defer testStore.Close()

	val := make([]byte, 5<<20+15)
	sum := sha256.Sum256(val)
	err := testStore.SetWithChecksum("set-with-checksum-large-stored", val, map[types.ChecksumAlgorithm][]byte{
		types.ChecksumAlgorithmSha256: sum[:],
	})
	require.NoError(t, err)

	result, err := testStore.Get("set-with-checksum-large-stored")
	require.NoError(t, err)
	require.Equal(t, val, result)
}
