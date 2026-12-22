package azureblob

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
)

// Storage interface that is implemented by storage providers
type Storage struct {
	client         *azblob.Client
	container      string
	requestTimeout time.Duration
	// httpClient is the client New made for the storage, whose idle connections Close releases; it is nil for a
	// client given to NewFromConnection, which stays the caller's.
	httpClient *http.Client
}

// maxPresize bounds how far Get trusts Content-Length for its up-front allocation.
const maxPresize = 64 << 20

// expMetadataKey is the blob metadata (x-ms-meta-exp) that holds an entry's deadline in Unix seconds.
const expMetadataKey = "exp"

// ErrInvalidKey is returned by Set for a key that contains a backslash, which Azure Blob Storage cannot keep in a blob name.
var ErrInvalidKey = errors.New("azureblob: key must not contain a backslash")

// New creates a new storage using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewWithContext creates a new storage, using ctx for the initialization
// operations (container creation and optional reset).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	// Set default config
	cfg := configure(config...)
	// Set the azure credentials
	cred, err := azblob.NewSharedKeyCredential(cfg.Credentials.Account, cfg.Credentials.Key)
	handleError(err)
	httpClient := newHTTPClient()
	client, err := azblob.NewClientWithSharedKeyCredential(cfg.Endpoint, cred, &azblob.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: httpClient},
	})
	handleError(err)

	storage := newStorage(ctx, client, cfg)
	storage.httpClient = httpClient
	return storage
}

// maxConns is the most connections a storage opens to the service, as many as the AWS SDK opens to a host by default.
const maxConns = 2048

// newHTTPClient returns a client with the Azure SDK's default transport settings and an idle pool as large as the
// connections it may open. The SDK keeps 10 idle connections to a host and opens as many as there are calls: all calls
// of a storage go to one host, so every burst of concurrent calls would close all but 10 of the connections it opened
// and the next burst dial them again, each closed connection holding its local port in TIME_WAIT until none is left to
// dial from. Here at most maxConns are opened, further calls wait for a free one, and idle ones still close after the
// idle timeout. The SDK's own default client cannot be reused for this: it is in an internal package.
func newHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxConns,
		MaxIdleConnsPerHost:   maxConns,
		MaxConnsPerHost:       maxConns,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion:    tls.VersionTLS12,
			Renegotiation: tls.RenegotiateFreelyAsClient,
		},
		HTTP2: &http.HTTP2Config{
			// as the SDK does: ping a connection idle for 10 seconds, close it if no answer comes within 5
			SendPingTimeout: 10 * time.Second,
			PingTimeout:     5 * time.Second,
		},
	}}
}

// NewFromConnection creates a new storage on an existing client, using context.Background()
// for the initialization operations.
func NewFromConnection(client *azblob.Client, config ...Config) *Storage {
	return NewFromConnectionWithContext(context.Background(), client, config...)
}

// NewFromConnectionWithContext creates a new storage on an existing client, which stays the caller's
// to manage, using ctx for the initialization operations (container creation and optional reset).
// Only the Container, RequestTimeout and Reset options are read; the account, key and endpoint come
// from the client, so Container is the one option this constructor requires.
func NewFromConnectionWithContext(ctx context.Context, client *azblob.Client, config ...Config) *Storage {
	if client == nil {
		panic("azureblob: nil client")
	}

	return newStorage(ctx, client, configureFromConnection(config...))
}

// newStorage prepares the container on client.
func newStorage(ctx context.Context, client *azblob.Client, cfg Config) *Storage {
	_, err := client.CreateContainer(ctx, cfg.Container, nil)
	if err != nil {
		if !bloberror.HasCode(err, bloberror.ContainerAlreadyExists) {
			panic(fmt.Sprintf("invalid config:, %v", err))
		}
	}
	storage := &Storage{
		client:         client,
		container:      cfg.Container,
		requestTimeout: cfg.RequestTimeout,
	}

	// Reset all entries if set to true
	if cfg.Reset {
		if err := storage.ResetWithContext(ctx); err != nil {
			panic(err)
		}
	}

	return storage
}

// isValidKey rejects a backslash; the service stores it as a forward slash, so `a\b` would name the blob of the key "a/b".
func isValidKey(key string) bool {
	return key != "" && !strings.Contains(key, `\`)
}

// GetWithContext gets value by key
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if !isValidKey(key) {
		return nil, nil
	}

	resp, err := s.client.DownloadStream(ctx, s.container, key, nil)
	if err != nil {
		if bloberror.HasCode(err, bloberror.BlobNotFound) {
			return nil, nil
		}
		return nil, withoutURL("get", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// blobs without a deadline, such as those written by older versions, never expire
	var exp int64
	for k, v := range resp.Metadata {
		// the SDK reports metadata names in header case ("Exp")
		if v != nil && strings.EqualFold(k, expMetadataKey) {
			exp, _ = strconv.ParseInt(*v, 10, 64)
		}
	}
	if exp != 0 && exp <= time.Now().Unix() {
		// drain small bodies so the keep-alive connection is reused
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, nil
	}

	var data bytes.Buffer
	if resp.ContentLength != nil && *resp.ContentLength > 0 && *resp.ContentLength <= maxPresize {
		// MinRead spare bytes take the final EOF read, which would grow the buffer otherwise.
		data.Grow(int(*resp.ContentLength) + bytes.MinRead)
	}
	_, err = data.ReadFrom(resp.Body)
	return data.Bytes(), err
}

// Get gets value by key
func (s *Storage) Get(key string) ([]byte, error) {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.GetWithContext(ctx, key)
}

// SetWithContext sets key with value
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if len(key) <= 0 {
		return nil
	}
	if !isValidKey(key) {
		return ErrInvalidKey
	}

	var opts *azblob.UploadBufferOptions
	if exp > 0 {
		// Round the one-second deadline up: truncating expires early, and a sub-second expiration would be stored as past.
		deadline := time.Now().Add(exp)
		expireAt := deadline.Unix()
		if deadline.Nanosecond() != 0 {
			expireAt++
		}
		value := strconv.FormatInt(expireAt, 10)
		opts = &azblob.UploadBufferOptions{
			Metadata: map[string]*string{expMetadataKey: &value},
		}
	}

	_, err := s.client.UploadBuffer(ctx, s.container, key, val, opts)
	return withoutURL("set", err)
}

// Set sets key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.SetWithContext(ctx, key, val, exp)
}

// DeleteWithContext deletes entry by key
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if !isValidKey(key) {
		return nil
	}

	_, err := s.client.DeleteBlob(ctx, s.container, key, nil)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return nil
	}
	return withoutURL("delete", err)
}

// Delete deletes entry by key
func (s *Storage) Delete(key string) error {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.DeleteWithContext(ctx, key)
}

// ResetWithContext resets all entries
func (s *Storage) ResetWithContext(ctx context.Context) error {
	//_, err := s.client.DeleteContainer(ctx, s.container, nil)
	//return err
	pager := s.client.NewListBlobsFlatPager(s.container, nil)

	for pager.More() {
		resp, err := pager.NextPage(ctx)
		if err != nil {
			return withoutURL("reset", err)
		}

		for _, v := range resp.Segment.BlobItems {
			_, err = s.client.DeleteBlob(ctx, s.container, *v.Name, nil)
			// A blob deleted since it was listed is already gone.
			if err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
				return withoutURL("reset", err)
			}
		}
	}

	return nil
}

// Reset resets all entries
func (s *Storage) Reset() error {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.ResetWithContext(ctx)
}

// Conn returns storage client
func (s *Storage) Conn() *azblob.Client {
	return s.client
}

// Close releases the idle connections of the client New made; a client given to NewFromConnection is left alone.
func (s *Storage) Close() error {
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	return nil
}

// Context for making requests will timeout if a non-zero timeout is configured
func (s *Storage) requestContext() (context.Context, context.CancelFunc) {
	if s.requestTimeout > 0 {
		return context.WithTimeout(context.Background(), s.requestTimeout)
	}
	return context.Background(), func() {}
}

// requestError replaces the text of a client error and keeps the error itself in the chain.
type requestError struct {
	msg string
	err error
}

func (e *requestError) Error() string { return e.msg }
func (e *requestError) Unwrap() error { return e.err }

// withoutURL keeps the request URL out of the text of an error returned by the client: the URL names the key
// (often a session ID or token), the account and the container, and the text of a service error also quotes the
// response body. errors.Is, errors.As and bloberror.HasCode still see the client's error, which has the full text.
func withoutURL(op string, err error) error {
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		code := respErr.ErrorCode
		if code == "" {
			code = http.StatusText(respErr.StatusCode)
		}
		return &requestError{msg: fmt.Sprintf("azureblob: %s failed: %d %s", op, respErr.StatusCode, code), err: err}
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		cause := urlErr.Err.Error()
		// a failed lookup names the host, which holds the account with the default endpoint, and so does a
		// certificate issued for another name
		if dnsErr, ok := errors.AsType[*net.DNSError](urlErr.Err); ok {
			cause = "lookup: " + dnsErr.Err
		} else if _, ok := errors.AsType[x509.HostnameError](urlErr.Err); ok {
			cause = "tls: the certificate is not valid for the endpoint's host"
		}
		return &requestError{msg: fmt.Sprintf("azureblob: %s failed: %s", op, cause), err: err}
	}
	return err
}

// handleError is a helper to panic on error
func handleError(err error) {
	if err != nil {
		panic(fmt.Sprintf("invalid config:, %v", err))
	}
}
