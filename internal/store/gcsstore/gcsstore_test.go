package gcsstore_test

import (
	"os"
	"testing"

	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/gcsstore"
	"github.com/amutable/hetchy/internal/store/storetest"
	"github.com/amutable/hetchy/internal/testenv"
)

const gcsConfig = "GCS ($STORAGE_EMULATOR_HOST for an emulator, or $GCS_TEST_BUCKET for a real bucket)"

// TestConformance runs against the GCS emulator at $STORAGE_EMULATOR_HOST
// (the devcontainer's fake-gcs-server), or an existing bucket named by
// $GCS_TEST_BUCKET on real GCS.
func TestConformance(t *testing.T) {
	testenv.Require(t, testenv.HaveGCS(), gcsConfig)
	s, prefix := testenv.GCS(t)
	storetest.Run(t, func(t *testing.T) (store.Store, string) { return s, prefix })
}

// TestEndpointConformance runs against the emulator as a GCS-compatible
// service of its own (Endpoint), as GCS_ENDPOINT configures one.
func TestEndpointConformance(t *testing.T) {
	host := os.Getenv("STORAGE_EMULATOR_HOST")
	testenv.Require(t, host != "", "the GCS emulator ($STORAGE_EMULATOR_HOST)")
	_, prefix := testenv.GCS(t) // creates the bucket, and removes what is left under prefix
	s, err := gcsstore.New(t.Context(), "hetchy-test", gcsstore.Endpoint(host, "token", "")...)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	storetest.Run(t, func(t *testing.T) (store.Store, string) { return s, prefix })
}

func TestRetention(t *testing.T) {
	testenv.Require(t, testenv.HaveGCS(), gcsConfig)
	s, _ := testenv.GCS(t)
	r, err := s.(store.RetentionReporter).Retention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != "soft delete" {
		t.Fatalf("Retention = %+v", r)
	}
	t.Logf("test bucket: %+v", r)
}
