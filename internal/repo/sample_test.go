package repo_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/dirstore"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// testdata/format-1 is a bucket in storage format 1, as this server wrote it
// once: what the format is, in bytes. It holds a repository of each object
// format, "sha1" and "sha256", each of a push with offset deltas, one with
// reference deltas, and API commits, some consolidated.
//
// If TestFormat1 fails, what the server writes has changed, or what it reads.
// If that was not meant, it is a bug. If it was, the format is another one:
// raise manifest.CurrentFormat or descriptorFormat as docs/ARCHITECTURE.md
// says (Format versions), and write a new sample beside this one:
//
//	HETCHY_WRITE_SAMPLE=1 go test -run TestWriteSample ./internal/repo
const format1 = "testdata/format-1"

// The files of the sample's main branches, by path.
var sampleFiles = map[string]string{"added": "by the API", "a": "a", "c": "c", "dir/deep/f.txt": strings.Repeat("a line that stays the same\n", 60) + "7"}

func TestWriteSample(t *testing.T) {
	if os.Getenv("HETCHY_WRITE_SAMPLE") == "" {
		t.Skip("HETCHY_WRITE_SAMPLE is not set")
	}
	if err := os.RemoveAll(format1); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(format1, 0o777); err != nil {
		t.Fatal(err)
	}
	s, err := dirstore.New(format1)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"sha1", "sha256"} {
		_, clk := newClockedRepos(t)
		repos := &repo.Repos{Store: s, Now: clk.now, ChunkSize: 1500}
		dir, refs := history(t, format)
		pushRefs(t, repos, format, dir, refs[3:], "--delta-base-offset")
		commit(t, repos, format, "added", "first")
		commit(t, repos, format, "added", "by the API")
		if n, err := repos.Consolidate(context.Background(), format); err != nil || n < 2 {
			t.Fatalf("Consolidate = %d, %v", n, err)
		}
		pushRefs(t, repos, format, dir, refs[:3], "") // reference deltas
	}
}

func TestFormat1(t *testing.T) {
	ctx := context.Background()
	sample, err := dirstore.New(format1)
	if err != nil {
		t.Fatal(err)
	}
	s := memstore.New()
	if err := sample.List(ctx, "", func(o store.Object) error {
		b, _, err := store.ReadAll(ctx, sample, o.Key)
		if err == nil {
			_, err = s.Put(ctx, o.Key, strings.NewReader(string(b)), store.Condition{})
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"sha1", "sha256"} {
		repos := &repo.Repos{Store: s}
		// Its packs' files are exactly those this server makes of their bytes.
		rep := check(t, repos, format, false)
		if !rep.OK || rep.Packs != 3 || rep.Refs != 6 {
			t.Errorf("%s: Check = %+v", format, rep)
		}
		wantFiles := func(when string) {
			t.Helper()
			snap, err := coldOpen(t, s, format)
			if err != nil {
				t.Fatalf("%s %s: %v", format, when, err)
			}
			if snap.Format.String() != format {
				t.Errorf("%s reads as %s", format, snap.Format)
			}
			for path, want := range sampleFiles {
				if got := fileAt(t, snap, "main", path); got != want {
					t.Errorf("%s %s: %s is %.40q, want %.40q", format, when, path, got, want)
				}
			}
		}
		wantFiles("as stored")

		// And it is written to as any other.
		commit(t, repos, format, "more", "on top")
		if _, err := repos.Consolidate(ctx, format); err != nil {
			t.Fatal(err)
		}
		wantFiles("written to")
		if rep := check(t, repos, format, false); !rep.OK {
			t.Errorf("%s written to: Check = %+v", format, rep)
		}
		dir := filepath.Join(t.TempDir(), "out")
		if rep, err := repos.Export(ctx, format, dir); err != nil || !rep.OK {
			t.Fatalf("%s: Export = %+v, %v", format, rep, err)
		}
		testenv.Git(t, dir, "fsck", "--full", "--strict")
	}
}
