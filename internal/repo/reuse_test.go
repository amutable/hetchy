package repo_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

// gitIndex runs git index-pack on a pack (refusing thin packs) and returns
// git verify-pack's listing of it. Both run in a SHA-256 repository, the
// object format of the tests' repositories.
func gitIndex(t *testing.T, pack []byte) string {
	t.Helper()
	dir := testenv.GitRepo(t)
	p := filepath.Join(dir, "p.pack")
	os.WriteFile(p, pack, 0o644)
	if out, err := testenv.TryGit(t, dir, "index-pack", p); err != nil {
		t.Fatalf("git index-pack: %v: %s", err, out)
	}
	out, err := testenv.TryGit(t, dir, "verify-pack", "-v", filepath.Join(dir, "p.idx"))
	if err != nil {
		t.Fatalf("git verify-pack: %v: %s", err, out)
	}
	return out + "\n" // as git prints it; TryGit trims
}

func TestPackReuse(t *testing.T) {
	for kind, flags := range map[string]string{"ofs-deltas": "--delta-base-offset", "ref-deltas": ""} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			repos, _ := newClockedRepos(t)
			repos.ChunkSize = 256
			data, commits := gitPack(t, flags)
			head := commits[len(commits)-1]
			if _, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, bytes.NewReader(data), repo.PushOptions{}); err != nil {
				t.Fatal(err)
			}
			snap, err := coldOpen(t, repos.Store, "r")
			if err != nil {
				t.Fatal(err)
			}

			// A clone sends every stored entry as it is, in stored order:
			// the very pack that was pushed.
			var clone bytes.Buffer
			if err := snap.WritePackFor(&clone, []oid.ID{head}, nil); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(clone.Bytes(), data) {
				t.Fatalf("clone pack differs from the stored one (%d bytes, stored %d)", clone.Len(), len(data))
			}
			if listing := gitIndex(t, clone.Bytes()); !strings.Contains(listing, "chain length = 1") {
				t.Fatalf("clone pack has no deltas:\n%s", listing)
			}

			// A fetch on top of commits[5]: deltas whose bases the client
			// has are sent whole, so the pack is complete (not thin).
			var fetch bytes.Buffer
			if err := snap.WritePackFor(&fetch, []oid.ID{head}, []oid.ID{commits[5]}); err != nil {
				t.Fatal(err)
			}
			if fetch.Len() >= clone.Len() {
				t.Fatalf("incremental pack is %d bytes, the clone %d", fetch.Len(), clone.Len())
			}
			gitIndex(t, fetch.Bytes())
		})
	}
}

// Stored bytes that do not match the index's CRCs are not sent.
func TestPackReuseCorrupt(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	repos.ChunkSize = 256
	data, commits := gitPack(t, "--delta-base-offset")
	head := commits[len(commits)-1]
	if _, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, bytes.NewReader(data), repo.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	chunks := keys(t, repos.Store, manifest.ChunkPrefix("r", ""))
	k := chunks[len(chunks)/2]
	b, _, _ := store.ReadAll(ctx, repos.Store, k)
	b[len(b)/2] ^= 0x01
	repos.Store.Put(ctx, k, bytes.NewReader(b), store.Condition{})
	snap, err := coldOpen(t, repos.Store, "r")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := snap.WritePackFor(&out, []oid.ID{head}, nil); err == nil {
		t.Fatal("sent a pack from corrupt chunks")
	}
}
