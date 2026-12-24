package s3store_test

import (
	"testing"

	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/storetest"
	"github.com/amutable/hetchy/internal/testenv"
)

const s3Config = "S3 ($S3_ENDPOINT for an S3-compatible service, or $S3_TEST_BUCKET for an AWS bucket)"

// TestConformance runs against the S3-compatible service at $S3_ENDPOINT
// (the devcontainer's SeaweedFS), or an existing bucket named by
// $S3_TEST_BUCKET (e.g. on AWS).
func TestConformance(t *testing.T) {
	testenv.Require(t, testenv.HaveS3(), s3Config)
	s, prefix := testenv.S3(t)
	storetest.Run(t, func(t *testing.T) (store.Store, string) { return s, prefix })
}

func TestRetention(t *testing.T) {
	testenv.Require(t, testenv.HaveS3(), s3Config)
	s, _ := testenv.S3(t)
	r, err := s.(store.RetentionReporter).Retention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != "versioning" {
		t.Fatalf("Retention = %+v", r)
	}
	t.Logf("test bucket: %+v", r)
}
