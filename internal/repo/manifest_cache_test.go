package repo

import (
	"context"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// A manifest read before is revalidated, not read again, while its version
// is current; once it changes, the new one is read, never the copy.
func TestManifestRevalidated(t *testing.T) {
	ctx := context.Background()
	ms := &store.Metered{Store: memstore.New()}
	r := &Repos{Store: ms}
	set := func(ref string) {
		t.Helper()
		_, err := manifest.Update(ctx, ms, "r", time.Now, func(m *manifest.Manifest) error {
			m.ObjectFormat = "sha1"
			m.Refs = map[string]string{ref: "1111111111111111111111111111111111111111"}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	open := func(want string) {
		t.Helper()
		s, err := r.Open(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, ok := s.Manifest.Refs[want]; !ok || len(s.Manifest.Refs) != 1 {
			t.Fatalf("refs %v, want only %s", s.Manifest.Refs, want)
		}
	}

	set("refs/heads/a")
	open("refs/heads/a") // read in full
	before := ms.Total.Reads.Load() - ms.Total.Stats.Load()
	open("refs/heads/a") // revalidated
	if data := ms.Total.Reads.Load() - ms.Total.Stats.Load() - before; data != 0 {
		t.Fatalf("an unchanged manifest was read again (%d data reads)", data)
	}
	set("refs/heads/b")
	open("refs/heads/b") // its version moved: read in full
}
