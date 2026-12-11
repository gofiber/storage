package s3

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/minio"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	bucket = "testbucket"
)

const (
	// minioImage is the default image used for running S3 in tests.
	minioImage              = "quay.io/minio/minio:latest"
	minioImageEnvVar string = "TEST_MINIO_IMAGE"
	minioUser        string = "minio-user"
	minioPass        string = "minio-password"
)

func newTestStore(t testing.TB) *Storage {
	img := minioImage
	if imgFromEnv := os.Getenv(minioImageEnvVar); imgFromEnv != "" {
		img = imgFromEnv
	}

	ctx := context.Background()

	c, err := minio.Run(ctx,
		img,
		minio.WithUsername(minioUser),
		minio.WithPassword(minioPass),
		testcontainers.WithWaitStrategy(
			wait.ForListeningPort("9000/tcp"),
			wait.ForHTTP("/minio/health/live").WithPort("9000"),
		),
	)
	if err != nil {
		panic(err)
	}

	conn, err := c.ConnectionString(ctx)
	if err != nil {
		panic(err)
	}

	testStore := New(
		Config{
			Bucket:   bucket,
			Endpoint: "http://" + conn,
			Region:   "us-east-1",
			Credentials: Credentials{
				AccessKey:       minioUser,
				SecretAccessKey: minioPass,
			},
			RequestTimeout: 3 * time.Second,
		},
	)

	// Create test bucket.
	err = testStore.CreateBucket(bucket)
	require.NoError(t, err)
	// Do not delete test bucket, as the container is disposed after each test.

	return testStore
}

// newFakeStore returns a store on an in-memory stand-in for S3, for keys that XML 1.0 cannot carry.
// Like S3, it lists such a key as a character reference, which no XML parser accepts, unless the
// request asks for encoding-type=url.
func newFakeStore(t testing.TB) *Storage {
	var (
		mu      sync.Mutex
		objects = map[string][]byte{}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")

		switch {
		case key == "" && r.Method == http.MethodGet:
			// ListObjectsV2
			encode, encodingType := fakeXMLKey, ""
			if r.URL.Query().Get("encoding-type") == "url" {
				encode, encodingType = url.QueryEscape, "<EncodingType>url</EncodingType>"
			}
			_, _ = io.WriteString(w, "<ListBucketResult>"+encodingType)
			for k := range objects {
				_, _ = io.WriteString(w, "<Contents><Key>"+encode(k)+"</Key></Contents>")
			}
			_, _ = io.WriteString(w, "</ListBucketResult>")
		case key == "" && r.Method == http.MethodPost:
			// DeleteObjects
			var req struct {
				Keys []string `xml:"Object>Key"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for _, k := range req.Keys {
				delete(objects, k)
			}
			_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
		case r.Method == http.MethodPut:
			objects[key], _ = io.ReadAll(r.Body)
		case r.Method == http.MethodGet:
			val, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
				return
			}
			_, _ = w.Write(val)
		case r.Method == http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(server.Close)

	return newStandInStore(t, server.URL, func(cfg *Config) { cfg.RequestTimeout = 3 * time.Second })
}

// newStandInStore returns a store on endpoint, a stand-in for S3, that sends each request once; tweaks adjust its
// Config first. It is closed when the test ends.
func newStandInStore(t testing.TB, endpoint string, tweaks ...func(*Config)) *Storage {
	t.Helper()

	cfg := Config{
		Bucket:   bucket,
		Endpoint: endpoint,
		Region:   "us-east-1",
		Credentials: Credentials{
			AccessKey:       minioUser,
			SecretAccessKey: minioPass,
		},
		MaxAttempts: 1,
	}
	for _, tweak := range tweaks {
		tweak(&cfg)
	}

	store := New(cfg)
	t.Cleanup(func() { _ = store.Close() }) //nolint:errcheck // best effort cleanup

	return store
}

// fakeXMLKey writes key as an unencoded listing does.
func fakeXMLKey(key string) string {
	var sb strings.Builder
	for _, r := range key {
		if r < 0x20 {
			fmt.Fprintf(&sb, "&#x%X;", r)
			continue
		}
		_ = xml.EscapeText(&sb, []byte(string(r)))
	}
	return sb.String()
}
