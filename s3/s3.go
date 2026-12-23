package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyendpoints "github.com/aws/smithy-go/endpoints"
)

// Storage interface that is implemented by storage providers
type Storage struct {
	svc *s3.Client
	//nolint:staticcheck // Kept for compatibility; transfermanager migration is a breaking refactor.
	uploader       *manager.Uploader
	requestTimeout time.Duration
	bucket         string
}

// maxPresize bounds how far Get trusts Content-Length for its up-front allocation.
const maxPresize = 64 << 20

// expMetadataKey is the user metadata (x-amz-meta-exp) that holds an entry's deadline in Unix seconds.
const expMetadataKey = "exp"

// encodedMetadataKey is the user metadata (x-amz-meta-encoded) that marks an object whose name objectName
// encoded. Earlier versions used every key as its object's name, so a key such as "%2Fa" named the object that
// "/a" maps to now; such an object has no marker, and Get does not read it for "/a".
const encodedMetadataKey = "encoded"

// objectMetadata returns the user metadata of the object that holds key, with its deadline if expireAt is set.
func objectMetadata(key string, expireAt int64) map[string]string {
	var metadata map[string]string
	if expireAt != 0 {
		metadata = map[string]string{expMetadataKey: strconv.FormatInt(expireAt, 10)}
	}
	if objectName(key) != key {
		if metadata == nil {
			metadata = make(map[string]string, 1)
		}
		metadata[encodedMetadataKey] = "1"
	}
	return metadata
}

// abortTimeout bounds the clean-up of a multipart upload whose context ended before the upload did.
const abortTimeout = 5 * time.Second

// leadingEncoder encodes the slashes and percent signs a key starts with, see objectName.
var leadingEncoder = strings.NewReplacer("/", "%2F", "%", "%25")

// resolverV2 is a custom endpoint resolver for S3
type resolverV2 struct{}

// ResolveEndpoint is a custom endpoint resolver for S3.
// It is used to set the endpoint to the S3 bucket.
func (*resolverV2) ResolveEndpoint(ctx context.Context, params s3.EndpointParameters) (
	smithyendpoints.Endpoint, error,
) {
	// delegate back to the default v2 resolver otherwise
	return s3.NewDefaultEndpointResolverV2().ResolveEndpoint(ctx, params)
}

// New creates a new storage
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create s3 session
	// If config fields of credentials not given, credentials are using from the environment variables, ~/.aws/credentials, or EC2 instance role.
	// If config fields of credentials given, credentials are using from config.
	//
	// Look at: https://aws.github.io/aws-sdk-go-v2/docs/configuring-sdk/#specifying-credentials
	awscfg, err := returnAWSConfig(cfg)
	if err != nil {
		panic(fmt.Sprintf("unable to load SDK config, %v", err))
	}

	// reference: https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-endpoints.html#with-both
	sess := s3.NewFromConfig(awscfg, func(o *s3.Options) {
		o.HTTPClient = keepConnections(o.HTTPClient)
		o.BaseEndpoint = aws.String(cfg.Endpoint)
		o.EndpointResolverV2 = &resolverV2{}
		o.UsePathStyle = true
	})

	return newStorage(sess, cfg)
}

// NewFromConnection creates a new storage on an existing S3 client, which stays the caller's to manage.
// Only the Bucket, RequestTimeout and Reset options are read; the endpoint and credentials come from the client.
func NewFromConnection(svc *s3.Client, config ...Config) *Storage {
	if svc == nil {
		panic("s3: nil client")
	}

	return newStorage(svc, configDefault(config...))
}

func newStorage(svc *s3.Client, cfg Config) *Storage {
	storage := &Storage{
		svc: svc,
		//nolint:staticcheck // Kept for compatibility; transfermanager migration is a breaking refactor.
		uploader:       manager.NewUploader(svc),
		requestTimeout: cfg.RequestTimeout,
		bucket:         cfg.Bucket,
	}

	// Reset all entries if set to true
	if cfg.Reset {
		if err := storage.Reset(); err != nil {
			panic(err)
		}
	}

	return storage
}

// GetWithContext gets value by key with context
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {

	if len(key) <= 0 {
		return nil, nil
	}

	// a plain GetObject, as the Downloader does not return the object's metadata
	out, err := s.svc.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &s.bucket,
		Key:    aws.String(objectName(key)),
	}, func(o *s3.Options) {
		// multipart objects have no full-object checksum, the SDK would log a warning per Get
		o.DisableLogOutputChecksumValidationSkipped = true
	})
	if _, ok := errors.AsType[*types.NoSuchKey](err); ok {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()

	// objects without a deadline, such as those written by older versions, never expire
	exp, _ := strconv.ParseInt(out.Metadata[expMetadataKey], 10, 64)
	// an encoded name without the marker is an object an earlier version stored for another key
	foreign := out.Metadata[encodedMetadataKey] == "" && objectName(key) != key
	if foreign || (exp != 0 && exp <= time.Now().Unix()) {
		// drain small bodies so the keep-alive connection is reused
		_, _ = io.Copy(io.Discard, io.LimitReader(out.Body, 64<<10))
		return nil, nil
	}

	var data bytes.Buffer
	if size := aws.ToInt64(out.ContentLength); size > 0 && size <= maxPresize {
		// MinRead spare bytes take the final EOF read, which is where the SDK verifies the checksum.
		data.Grow(int(size) + bytes.MinRead)
	}
	if _, err := data.ReadFrom(out.Body); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

// Get gets value by key
func (s *Storage) Get(key string) ([]byte, error) {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.GetWithContext(ctx, key)
}

// SetWithContext key with value and expiration time with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if len(key) <= 0 {
		return nil
	}

	var expireAt int64
	if exp > 0 {
		// Round the one-second deadline up: truncating expires early, and a sub-second expiration would be stored as past.
		deadline := time.Now().Add(exp)
		expireAt = deadline.Unix()
		if deadline.Nanosecond() != 0 {
			expireAt++
		}
	}
	input := &s3.PutObjectInput{
		Bucket:   &s.bucket,
		Key:      aws.String(objectName(key)),
		Body:     bytes.NewReader(val),
		Metadata: objectMetadata(key, expireAt),
	}

	return s.upload(ctx, input)
}

// upload sends input through the uploader, which switches to a multipart upload for large values.
func (s *Storage) upload(ctx context.Context, input *s3.PutObjectInput) error {
	//nolint:staticcheck // Kept for compatibility; transfermanager migration is a breaking refactor.
	_, err := s.uploader.Upload(ctx, input)

	// The uploader aborts a failed multipart upload with ctx itself. Once ctx is done that request is never sent,
	// and the parts would stay in the bucket, out of reach of Get, Delete and Reset, so it is repeated detached.
	if failure, ok := errors.AsType[manager.MultiUploadFailure](err); ok && ctx.Err() != nil {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
		defer cancel()

		_, _ = s.svc.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{
			Bucket:   input.Bucket,
			Key:      input.Key,
			UploadId: aws.String(failure.UploadID()),
		})
	}

	return err
}

// Set key with value and expiration time
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.SetWithContext(ctx, key, val, exp)
}

// DeleteWithContext deletes entry by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if len(key) <= 0 {
		return nil
	}

	return s.deleteObject(ctx, objectName(key))
}

// Delete deletes entry by key
func (s *Storage) Delete(key string) error {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.DeleteWithContext(ctx, key)
}

// ResetWithContext resets all entries, including unexpired ones with context
func (s *Storage) ResetWithContext(ctx context.Context) error {
	paginator := s3.NewListObjectsV2Paginator(s.svc, &s3.ListObjectsV2Input{
		Bucket: &s.bucket,
		// The listing is XML, which cannot carry every key (a control character, for one), so ask for
		// percent-encoded keys: a single such key would otherwise fail the decoding of its whole page.
		EncodingType: types.EncodingTypeUrl,
	})

	var errs []error
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return err
		}

		// the listing holds object names, which objectName must not encode again
		names := make([]string, 0, len(page.Contents))
		for _, object := range page.Contents {
			name := aws.ToString(object.Key)
			// the reply names the encoding it used; a service that ignores the request sends plain keys
			if page.EncodingType == types.EncodingTypeUrl {
				if name, err = url.QueryUnescape(name); err != nil {
					return err
				}
			}
			names = append(names, name)
		}

		refused, err := s.deleteObjects(ctx, names)
		if err != nil {
			return err
		}
		// A refused key does not end the reset: the remaining pages are still deleted, as in the minio driver.
		if refused != nil {
			errs = append(errs, refused)
		}
	}

	return errors.Join(errs...)
}

// maxDeleteBatch is the most objects S3 accepts in one DeleteObjects request.
const maxDeleteBatch = 1000

// deleteObjects deletes the named objects in DeleteObjects batches of up to maxDeleteBatch, except those its XML
// body cannot name: the SDK would write U+FFFD in place of their characters and so delete a different object, or
// none. These are deleted one by one, where the name travels in the URL as it does for Get and Set. refused reports
// the objects the batches kept, err a request that failed.
func (s *Storage) deleteObjects(ctx context.Context, names []string) (refused, err error) {
	var objects []types.ObjectIdentifier
	for _, name := range names {
		if !xmlSafe(name) {
			if err := s.deleteObject(ctx, name); err != nil {
				return nil, err
			}
			continue
		}

		objects = append(objects, types.ObjectIdentifier{
			Key: aws.String(name),
		})
	}

	// Chunk yields no empty batch, which DeleteObjects would reject.
	var failed []types.Error
	for batch := range slices.Chunk(objects, maxDeleteBatch) {
		out, err := s.svc.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: &s.bucket,
			Delete: &types.Delete{
				Objects: batch,
			},
		})
		if err != nil {
			return nil, err
		}
		failed = append(failed, out.Errors...)
	}

	return deleteObjectsError(failed), nil
}

// deleteObject deletes the object of the given name.
func (s *Storage) deleteObject(ctx context.Context, name string) error {
	_, err := s.svc.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: &s.bucket,
		Key:    aws.String(name),
	})

	return err
}

// xmlSafe reports whether name is valid UTF-8 and holds only characters that XML 1.0 allows.
func xmlSafe(name string) bool {
	if !utf8.ValidString(name) {
		return false
	}

	for _, r := range name {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0xFFFE || r == 0xFFFF {
			return false
		}
	}

	return true
}

// deleteObjectsError turns the per-key failures of a DeleteObjects response into an error. S3 answers a
// batch with 200 and lists the keys it did not delete, so a nil request error does not mean they are gone.
// The keys are left out of the message, as they may be secrets such as session IDs.
func deleteObjectsError(failed []types.Error) error {
	if len(failed) == 0 {
		return nil
	}

	return fmt.Errorf("s3: %d objects were not deleted, first error: %s", len(failed), aws.ToString(failed[0].Code))
}

// Reset resets all entries, including unexpired ones
func (s *Storage) Reset() error {
	ctx, cancel := s.requestContext()
	defer cancel()

	return s.ResetWithContext(ctx)
}

// Close the database
func (s *Storage) Close() error {
	return nil
}

// objectName returns the name of the object that holds key. Some S3-compatible servers, MinIO among them, drop
// the slashes an object name starts with, so these are percent-encoded to keep the key apart from the same key
// without them. Percent signs among them are encoded as well, so that no two keys share a name.
func objectName(key string) string {
	rest := strings.TrimLeft(key, "/%")
	return leadingEncoder.Replace(key[:len(key)-len(rest)]) + rest
}

// Conn returns database client.
func (s *Storage) Conn() *s3.Client {
	return s.svc
}

// Context for making requests will timeout if a non-zero timeout is configured
func (s *Storage) requestContext() (context.Context, context.CancelFunc) {
	if s.requestTimeout > 0 {
		return context.WithTimeout(context.Background(), s.requestTimeout)
	}
	return context.Background(), func() {}
}

// keepConnections raises the idle pool of the SDK's HTTP client to the number of connections it may open. By default
// the SDK opens up to 2048 connections to a host but keeps only 10 of them idle. All calls of a storage go to one host,
// so every burst of concurrent calls would close the rest and the next burst dial them again, each closed connection
// holding its local port in TIME_WAIT until none is left to dial from. Idle connections still close after the
// transport's idle timeout.
func keepConnections(client s3.HTTPClient) s3.HTTPClient {
	buildable, ok := client.(*awshttp.BuildableClient)
	if !ok {
		return client
	}

	return buildable.WithTransportOptions(func(tr *http.Transport) {
		tr.MaxIdleConnsPerHost = max(tr.MaxIdleConnsPerHost, tr.MaxConnsPerHost)
		// zero is no limit on the idle connections of all hosts together
		if tr.MaxIdleConns != 0 {
			tr.MaxIdleConns = max(tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
		}
	})
}

func returnAWSConfig(cfg Config) (aws.Config, error) {
	if cfg.Credentials != (Credentials{}) {
		creds := credentials.NewStaticCredentialsProvider(cfg.Credentials.AccessKey, cfg.Credentials.SecretAccessKey, "")
		return awsconfig.LoadDefaultConfig(context.TODO(),
			awsconfig.WithRegion(cfg.Region),
			awsconfig.WithCredentialsProvider(creds),
			awsconfig.WithRetryer(func() aws.Retryer {
				return retry.AddWithMaxAttempts(retry.NewStandard(), cfg.MaxAttempts)
			}),
		)
	}

	return awsconfig.LoadDefaultConfig(context.TODO(),
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithRetryer(func() aws.Retryer {
			return retry.AddWithMaxAttempts(retry.NewStandard(), cfg.MaxAttempts)
		}),
	)
}
