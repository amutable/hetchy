package repo_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

// deltaPack builds a pack of a history in which one large file changes a
// line at a time, so most of the pack is deltas, many of them on bases in
// earlier chunks. It returns the pack and the commits, oldest first. The
// deltas name their bases by id (git pack-objects' default).
func deltaPack(t *testing.T) ([]byte, []oid.ID) {
	return gitPack(t, "")
}

// gitPack is deltaPack with extra pack-objects flags.
func gitPack(t *testing.T, flags string) ([]byte, []oid.ID) {
	src := testenv.GitRepo(t)
	lines := make([]string, 300)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d of a file that changes slowly", i)
	}
	var commits []oid.ID
	for i := range 12 {
		lines[i*20] = fmt.Sprintf("changed in commit %d", i)
		h := testenv.Commit(t, src, fmt.Sprintf("c%d", i), map[string]string{
			"big":                   strings.Join(lines, "\n"),
			fmt.Sprintf("f%d", i%3): fmt.Sprint(i),
		})
		commits = append(commits, oid.MustParseAny(h))
	}
	cmd := exec.Command("sh", "-c", "git rev-list --objects --all | git pack-objects --stdout --window=50 --depth=10 "+flags)
	cmd.Dir = src
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %s", err, errb.String())
	}
	return out.Bytes(), commits
}

// countingStore counts ranged reads, and the objects written.
type countingStore struct {
	store.Store
	ranges atomic.Int64
	puts   atomic.Int64
}

func (c *countingStore) Put(ctx context.Context, key string, r io.Reader, cond store.Condition) (store.Object, error) {
	c.puts.Add(1)
	return c.Store.Put(ctx, key, r, cond)
}

func (c *countingStore) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	c.ranges.Add(1)
	return c.Store.GetRange(ctx, key, off, n)
}

// storedPack reads a pack back from its chunks, and its index.
func storedPack(t *testing.T, s store.Store, name string) (pack, idx []byte) {
	t.Helper()
	ctx := context.Background()
	for _, k := range keys(t, s, manifest.ChunkPrefix("r", name[len(name)-16:])) {
		b, _, err := store.ReadAll(ctx, s, k)
		if err != nil {
			t.Fatal(err)
		}
		pack = append(pack, b...)
	}
	idx, _, err := store.ReadAll(ctx, s, manifest.PackKey("r", name, "idx"))
	if err != nil {
		t.Fatal(err)
	}
	return pack, idx
}

// A pack is indexed as it streams in, reading delta bases back from the
// chunks already uploaded, and the index is the one Git would write: also
// when every part of indexing spills to the store, in runs of a few
// entries each.
func TestStreamingIndex(t *testing.T) {
	testenv.Run(t, func(t *testing.T, backend store.Store) {
		for kind, flags := range map[string]string{"ref-deltas": "", "ofs-deltas": "--delta-base-offset"} {
			for name, spill := range map[string]int{"in-memory": 0, "spilled": 256} {
				t.Run(kind+"/"+name, func(t *testing.T) {
					testStreamingIndex(t, testenv.Prefixed(backend, kind+"/"+name+"/"), flags, spill)
				})
			}
		}
	})
}

func testStreamingIndex(t *testing.T, backend store.Store, flags string, spill int) {
	{
		ctx := context.Background()
		s := &countingStore{Store: backend}
		repos := &repo.Repos{Store: s, ChunkSize: 256, SpillBytes: spill}
		data, commits := gitPack(t, flags)
		head := commits[len(commits)-1]
		res, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, bytes.NewReader(data), repo.PushOptions{})
		if err != nil || res[0].Err != "" {
			t.Fatalf("Push = %+v, %v", res, err)
		}
		if s.ranges.Load() == 0 {
			t.Fatal("indexing read nothing back from the store: the test pack is too small")
		}

		m, _, err := manifest.Load(ctx, s, "r")
		if err != nil {
			t.Fatal(err)
		}
		pack, idx := storedPack(t, s, m.Packs[0])
		if !bytes.Equal(pack, data) {
			t.Fatal("stored chunks differ from the pack pushed")
		}
		// Nothing spilled is left behind: every chunk is the pack's.
		chunks := keys(t, s, manifest.ChunkPrefix("r", ""))
		for _, k := range chunks {
			if !strings.HasPrefix(k, manifest.ChunkPrefix("r", m.Packs[0][len(m.Packs[0])-16:])) {
				t.Fatalf("%s left behind", k)
			}
		}
		// Beyond the chunks, the index, entry list, commit graph,
		// descriptor and manifest, anything written was spilled.
		if spilled := s.puts.Load() - int64(len(chunks)) - 5; (spill > 0) != (spilled > 0) {
			t.Fatalf("%d objects spilled with a budget of %d bytes", spilled, spill)
		}
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "p.pack"), pack, 0o644)
		if out, err := exec.Command("git", "index-pack", "--object-format=sha256", "-o", filepath.Join(dir, "p.idx"), filepath.Join(dir, "p.pack")).CombinedOutput(); err != nil {
			t.Fatalf("git index-pack: %v: %s", err, out)
		}
		want, _ := os.ReadFile(filepath.Join(dir, "p.idx"))
		if !bytes.Equal(idx, want) {
			t.Fatalf("index differs from git index-pack's (%d bytes, want %d)", len(idx), len(want))
		}

		// Every commit reads back, from a cold cache.
		snap, err := coldOpen(t, s, "r")
		if err != nil {
			t.Fatal(err)
		}
		for i := range commits {
			if _, err := snap.Resolve(fmt.Sprintf("main~%d", i)); err != nil {
				t.Fatalf("main~%d: %v", i, err)
			}
		}
	}
}

// A push whose branch update rewrites history is detected from the pack
// just written, read in place from its chunks.
func TestNonFastForwardFromChunks(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	repos.ChunkSize = 256
	data, commits := deltaPack(t)
	if _, err := repos.Push(ctx, "r", []repo.Command{{New: commits[5], Ref: "refs/heads/main"}}, bytes.NewReader(data), repo.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	// Forward, then back: the pack is only needed for the check.
	res, err := repos.Push(ctx, "r", []repo.Command{{Old: commits[5], New: commits[11], Ref: "refs/heads/main"}}, nil, repo.PushOptions{})
	if err != nil || res[0].Err != "" || res[0].NonFastForward {
		t.Fatalf("fast-forward = %+v, %v", res, err)
	}
	res, err = repos.Push(ctx, "r", []repo.Command{{Old: commits[11], New: commits[2], Ref: "refs/heads/main"}}, nil, repo.PushOptions{NonFastForward: repo.RefuseNonFastForward})
	if err != nil || res[0].Err != "non-fast-forward" {
		t.Fatalf("rewind = %+v, %v", res, err)
	}
}

func TestBadPacksRefused(t *testing.T) {
	ctx := context.Background()
	data, commits := deltaPack(t)
	head := commits[len(commits)-1]
	for name, body := range map[string][]byte{
		"trailing data": append(bytes.Clone(data), "more"...),
		"truncated":     data[:len(data)-30],
		"bad checksum":  append(bytes.Clone(data[:len(data)-1]), data[len(data)-1]^1),
	} {
		t.Run(name, func(t *testing.T) {
			repos, _ := newClockedRepos(t)
			repos.ChunkSize = 256
			_, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, bytes.NewReader(body), repo.PushOptions{})
			var pe *repo.PackError
			if !errors.As(err, &pe) {
				t.Fatalf("Push = %v, want a PackError", err)
			}
			if ks := keys(t, repos.Store, "repos/r/"); len(ks) != 0 {
				t.Fatalf("refused push left %v", ks)
			}
		})
	}
}

// failingReader fails after n bytes, as a dropped connection would.
type failingReader struct {
	r io.Reader
	n int
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("connection reset")
	}
	n, err := f.r.Read(p[:min(len(p), f.n)])
	f.n -= n
	return n, err
}

func TestDroppedPushCleansUp(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	repos.ChunkSize = 256
	data, commits := deltaPack(t)
	_, err := repos.Push(ctx, "r", []repo.Command{{New: commits[0], Ref: "refs/heads/main"}},
		&failingReader{bytes.NewReader(data), len(data) / 2}, repo.PushOptions{})
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("Push = %v, want the read error", err)
	}
	if ks := keys(t, repos.Store, "repos/r/"); len(ks) != 0 {
		t.Fatalf("dropped push left %v", ks)
	}
}
