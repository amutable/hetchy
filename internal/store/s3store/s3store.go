// Package s3store is a store.Store on Amazon S3 or any S3-compatible service
// that honours conditional writes (If-Match and If-None-Match on PutObject).
package s3store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/amutable/hetchy/internal/store"
)

// Config selects a bucket and, for non-AWS services, how to reach it.
// Credentials and region come from the AWS SDK's default chain (environment,
// shared config, instance or workload identity) unless set here.
type Config struct {
	Bucket string
	// Endpoint is the service URL for S3-compatible stores, e.g.
	// http://seaweedfs:8333. Empty means AWS S3.
	Endpoint string
	// Region overrides the SDK's region. S3-compatible stores usually
	// accept any value; us-east-1 is used when none is configured.
	Region string
	// PathStyle addresses the bucket as a path (endpoint/bucket/key) rather
	// than a host name (bucket.endpoint/key). Most on-prem stores need it;
	// it is forced on when Endpoint is set.
	PathStyle bool
}

// Store is a store.Store on one S3 bucket.
type Store struct {
	client *s3.Client
	bucket string
}

var _ store.Store = (*Store)(nil)

// New connects to the bucket described by cfg.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("s3store: no bucket")
	}
	var opts []func(*config.LoadOptions) error
	if cfg.Region != "" {
		opts = append(opts, config.WithRegion(cfg.Region))
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("s3store: %w", err)
	}
	if awsCfg.Region == "" {
		awsCfg.Region = "us-east-1"
	}
	// Retry transient failures more than the SDK's default three attempts.
	// A retried conditional write that had in fact landed comes back as a
	// precondition failure, which callers already handle: packs are
	// create-if-absent, and manifest.Update recognises its own write.
	awsCfg.Retryer = func() aws.Retryer {
		return retry.AddWithMaxAttempts(retry.NewStandard(), 6)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
			o.UsePathStyle = true
			// S3-compatible stores do not all speak the SDK's newer
			// default checksum headers; only send them when required.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
		if cfg.PathStyle {
			o.UsePathStyle = true
		}
	})
	return &Store{client: client, bucket: cfg.Bucket}, nil
}

// Client returns the underlying S3 client.
func (s *Store) Client() *s3.Client { return s.client }

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, store.Object{}, mapErr(err)
	}
	return out.Body, store.Object{
		Key:     key,
		Version: store.Version(aws.ToString(out.ETag)),
		Size:    aws.ToInt64(out.ContentLength),
	}, nil
}

func (s *Store) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if length == 0 {
		if _, err := s.Stat(ctx, key); err != nil {
			return nil, err
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	rng := fmt.Sprintf("bytes=%d-", offset)
	if length > 0 {
		rng = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key, Range: &rng})
	if err != nil {
		return nil, mapErr(err)
	}
	return out.Body, nil
}

func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return store.Object{}, mapErr(err)
	}
	return store.Object{
		Key:      key,
		Version:  store.Version(aws.ToString(out.ETag)),
		Size:     aws.ToInt64(out.ContentLength),
		Modified: aws.ToTime(out.LastModified),
	}, nil
}

func (s *Store) Put(ctx context.Context, key string, r io.Reader, cond store.Condition) (store.Object, error) {
	if !cond.Valid() {
		return store.Object{}, store.ErrInvalidCondition
	}
	// The SDK signs the payload, which needs a seekable body of known
	// length. Spool anything else to a temporary file.
	body, size, cleanup, err := seekable(r)
	if err != nil {
		return store.Object{}, fmt.Errorf("s3store: %w", err)
	}
	defer cleanup()

	in := &s3.PutObjectInput{
		Bucket:        &s.bucket,
		Key:           &key,
		Body:          body,
		ContentLength: aws.Int64(size),
	}
	switch {
	case cond.IfAbsent:
		in.IfNoneMatch = aws.String("*")
	case cond.IfMatch != "":
		in.IfMatch = aws.String(string(cond.IfMatch))
	}
	out, err := s.client.PutObject(ctx, in)
	if err != nil {
		err = mapErr(err)
		if cond.IfMatch != "" && errors.Is(err, store.ErrNotFound) {
			// S3 answers If-Match on a missing key with 404, not 412:
			// either way the condition did not hold.
			err = fmt.Errorf("%w: %v", store.ErrPrecondition, err)
		}
		return store.Object{}, err
	}
	return store.Object{Key: key, Version: store.Version(aws.ToString(out.ETag)), Size: size}, nil
}

func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	if err = mapErr(err); errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (s *Store) List(ctx context.Context, prefix string, fn func(store.Object) error) error {
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return mapErr(err)
		}
		for _, o := range page.Contents {
			if err := fn(store.Object{
				Key:      aws.ToString(o.Key),
				Version:  store.Version(aws.ToString(o.ETag)),
				Size:     aws.ToInt64(o.Size),
				Modified: aws.ToTime(o.LastModified),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Retention reports whether the bucket keeps old versions of objects. It
// needs s3:GetBucketVersioning. Versioned buckets keep noncurrent versions
// until a lifecycle rule expires them, so Duration is zero.
func (s *Store) Retention(ctx context.Context) (store.Retention, error) {
	out, err := s.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: &s.bucket})
	if err != nil {
		return store.Retention{}, mapErr(err)
	}
	return store.Retention{Kind: "versioning", Enabled: out.Status == types.BucketVersioningStatusEnabled}, nil
}

var _ store.RetentionReporter = (*Store)(nil)

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var nsk *types.NoSuchKey
	var nf *types.NotFound
	if errors.As(err, &nsk) || errors.As(err, &nf) {
		return fmt.Errorf("%w: %v", store.ErrNotFound, err)
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return fmt.Errorf("%w: %v", store.ErrNotFound, err)
		case "PreconditionFailed", "ConditionalRequestConflict":
			return fmt.Errorf("%w: %v", store.ErrPrecondition, err)
		}
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case http.StatusNotFound:
			return fmt.Errorf("%w: %v", store.ErrNotFound, err)
		case http.StatusPreconditionFailed, http.StatusConflict:
			// 409 is S3's answer to a conditional write that raced
			// another in flight on the same key.
			return fmt.Errorf("%w: %v", store.ErrPrecondition, err)
		}
	}
	return err
}

func seekable(r io.Reader) (io.ReadSeeker, int64, func(), error) {
	if rs, ok := r.(io.ReadSeeker); ok {
		cur, err := rs.Seek(0, io.SeekCurrent)
		if err == nil {
			end, err := rs.Seek(0, io.SeekEnd)
			if err == nil {
				if _, err = rs.Seek(cur, io.SeekStart); err == nil {
					return io.NewSectionReader(readerAt{rs}, cur, end-cur), end - cur, func() {}, nil
				}
			}
		}
	}
	f, err := os.CreateTemp("", "hetchy-put-*")
	if err != nil {
		return nil, 0, nil, err
	}
	cleanup := func() { f.Close(); os.Remove(f.Name()) }
	n, err := io.Copy(f, r)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		cleanup()
		return nil, 0, nil, err
	}
	return f, n, cleanup, nil
}

// readerAt adapts a ReadSeeker to ReaderAt for io.SectionReader. It is used
// by one goroutine at a time.
type readerAt struct{ rs io.ReadSeeker }

func (r readerAt) ReadAt(p []byte, off int64) (int, error) {
	if _, err := r.rs.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(r.rs, p)
}
