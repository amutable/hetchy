// Package testenv gives tests a fresh store on every backend available:
// always memory, S3 when $S3_ENDPOINT or $S3_TEST_BUCKET is set, GCS when
// $STORAGE_EMULATOR_HOST or $GCS_TEST_BUCKET is set.
//
// On S3 and GCS every test shares one bucket ($S3_TEST_BUCKET or
// $GCS_TEST_BUCKET, else "hetchy-test", created if missing) and gets a key
// prefix of its own, removed when the test ends. Creating a bucket per test
// exhausts emulators (SeaweedFS allocates volumes per bucket).
package testenv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"

	gcs "cloud.google.com/go/storage"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"google.golang.org/api/googleapi"

	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/gcsstore"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/store/s3store"
)

// Backend is a named way to get a store.
type Backend struct {
	Name string
	// New returns a store and a key prefix no other test uses.
	New func(t *testing.T) (store.Store, string)
}

// HaveS3 reports whether an S3 service is configured.
func HaveS3() bool { return os.Getenv("S3_ENDPOINT") != "" || os.Getenv("S3_TEST_BUCKET") != "" }

// HaveGCS reports whether GCS (or its emulator) is configured.
func HaveGCS() bool {
	return os.Getenv("STORAGE_EMULATOR_HOST") != "" || os.Getenv("GCS_TEST_BUCKET") != ""
}

// Require skips the test when a backend is not configured, except on CI
// ($CI set, as GitHub Actions does), where it fails: a CI run that lost its
// emulators must not pass by skipping them.
func Require(t testing.TB, have bool, what string) {
	t.Helper()
	switch {
	case have:
	case os.Getenv("CI") != "":
		t.Fatalf("%s is not configured on CI", what)
	default:
		t.Skipf("%s is not configured", what)
	}
}

// Backends returns every backend this environment can run.
func Backends() []Backend {
	b := []Backend{{"memory", func(*testing.T) (store.Store, string) { return memstore.New(), "" }}}
	if HaveS3() {
		b = append(b, Backend{"s3", S3})
	}
	if HaveGCS() {
		b = append(b, Backend{"gcs", GCS})
	}
	return b
}

// Run runs fn once per backend, as a subtest, on a store confined to the
// test's prefix. On CI, every backend must be configured.
func Run(t *testing.T, fn func(t *testing.T, s store.Store)) {
	if os.Getenv("CI") != "" {
		Require(t, HaveS3(), "S3 ($S3_ENDPOINT or $S3_TEST_BUCKET)")
		Require(t, HaveGCS(), "GCS ($STORAGE_EMULATOR_HOST or $GCS_TEST_BUCKET)")
	}
	for _, b := range Backends() {
		t.Run(b.Name, func(t *testing.T) {
			s, prefix := b.New(t)
			if prefix != "" {
				s = Prefixed(s, prefix)
			}
			fn(t, s)
		})
	}
}

// RandomID returns a short random hex string.
func RandomID(t testing.TB) string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func bucketName(env string) string {
	if b := os.Getenv(env); b != "" {
		return b
	}
	return "hetchy-test"
}

// cleanup removes every object under prefix when the test ends.
func cleanup(t *testing.T, s store.Store, prefix string) {
	t.Cleanup(func() {
		ctx := context.Background()
		_ = s.List(ctx, prefix, func(o store.Object) error { return s.Delete(ctx, o.Key) })
	})
}

// S3 returns the shared S3 test bucket and a fresh prefix in it.
func S3(t *testing.T) (store.Store, string) {
	ctx := context.Background()
	bucket := bucketName("S3_TEST_BUCKET")
	s, err := s3store.New(ctx, s3store.Config{Bucket: bucket, Endpoint: os.Getenv("S3_ENDPOINT")})
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("S3_TEST_BUCKET") == "" {
		_, err := s.Client().CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket})
		var owned *types.BucketAlreadyOwnedByYou
		var exists *types.BucketAlreadyExists
		if err != nil && !errors.As(err, &owned) && !errors.As(err, &exists) {
			t.Fatalf("CreateBucket(%s): %v", bucket, err)
		}
	}
	prefix := "test-" + RandomID(t) + "/"
	cleanup(t, s, prefix)
	return s, prefix
}

// GCS returns the shared GCS test bucket and a fresh prefix in it.
func GCS(t *testing.T) (store.Store, string) {
	ctx := context.Background()
	bucket := bucketName("GCS_TEST_BUCKET")
	s, err := gcsstore.New(ctx, bucket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if os.Getenv("GCS_TEST_BUCKET") == "" {
		err := s.Client().Bucket(bucket).Create(ctx, "hetchy-test", nil)
		var gErr *googleapi.Error
		if err != nil && !(errors.As(err, &gErr) && gErr.Code == 409) && !errors.Is(err, gcs.ErrBucketNotExist) {
			t.Fatalf("create bucket %s: %v", bucket, err)
		}
	}
	prefix := "test-" + RandomID(t) + "/"
	cleanup(t, s, prefix)
	return s, prefix
}
