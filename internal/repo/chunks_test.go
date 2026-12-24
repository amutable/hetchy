package repo_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
)

// keys lists the store's keys under prefix.
func keys(t *testing.T, s store.Store, prefix string) []string {
	t.Helper()
	var ks []string
	if err := s.List(context.Background(), prefix, func(o store.Object) error {
		ks = append(ks, o.Key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ks
}

func coldOpen(t *testing.T, s store.Store, name string) (*repo.Snapshot, error) {
	t.Helper()
	cold := &repo.Repos{Store: s}
	snap, err := cold.Open(context.Background(), name)
	if err == nil {
		t.Cleanup(func() { snap.Close() })
	}
	return snap, err
}

// A pack is stored as chunks and a descriptor, and reads back whole.
func TestChunkedPack(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	repos.ChunkSize = 100
	p, head := pack(t)
	info, _ := p.Stat()
	res, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, p, repo.PushOptions{})
	if err != nil || res[0].Err != "" {
		t.Fatalf("Push = %+v, %v", res, err)
	}
	chunks := keys(t, repos.Store, manifest.ChunkPrefix("r", ""))
	if want := int((info.Size() + 99) / 100); len(chunks) != want {
		t.Fatalf("%d chunks for a %d-byte pack, want %d", len(chunks), info.Size(), want)
	}
	var exts []string
	for _, k := range keys(t, repos.Store, "repos/r/packs/") {
		exts = append(exts, k[strings.LastIndexByte(k, '.')+1:])
	}
	if strings.Join(exts, ",") != "chunks,entries,graph,idx" {
		t.Fatalf("pack objects %v, want a descriptor, an entry list, a commit graph and an index", exts)
	}
	snap, err := coldOpen(t, repos.Store, "r")
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Has(head) {
		t.Fatal("cold snapshot lacks the pushed commit")
	}
}

// A chunk shorter than its descriptor says fails the reads that reach it.
func TestShortChunk(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	repos.ChunkSize = 100
	p, head := pack(t)
	if _, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, p, repo.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys(t, repos.Store, manifest.ChunkPrefix("r", "")) {
		b, _, _ := store.ReadAll(ctx, repos.Store, k)
		repos.Store.Put(ctx, k, bytes.NewReader(b[:len(b)-1]), store.Condition{})
	}
	snap, err := coldOpen(t, repos.Store, "r")
	if err != nil {
		t.Fatal(err)
	}
	// The commit comes from the commit graph; its tree, from the chunks.
	if _, _, err := snap.List(head, "", false); err == nil {
		t.Fatal("read an object from short chunks")
	}
}

// A descriptor and an index that do not belong together are refused.
func TestIndexForAnotherPack(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	commit(t, repos, "r", "a", "1")
	commit(t, repos, "r", "b", "2")
	m, _, _ := manifest.Load(ctx, repos.Store, "r")
	other, _, _ := store.ReadAll(ctx, repos.Store, manifest.PackKey("r", m.Packs[1], "idx"))
	repos.Store.Put(ctx, manifest.PackKey("r", m.Packs[0], "idx"), bytes.NewReader(other), store.Condition{})
	if _, err := coldOpen(t, repos.Store, "r"); err == nil || !strings.Contains(err.Error(), "names pack") {
		t.Fatalf("Open = %v, want the index refused", err)
	}
}

// slowReader advances the clock once its first read's data has been
// consumed (at its second read), as a long upload would.
type slowReader struct {
	r     io.Reader
	clk   *clock
	by    time.Duration
	reads int
}

func (s *slowReader) Read(p []byte) (int, error) {
	if s.reads++; s.reads == 2 {
		s.clk.add(s.by)
	}
	return s.r.Read(p[:min(len(p), 150)])
}

// An upload whose chunks took longer than manifest.MaxUpload is not named
// by a descriptor (GC may already judge its first chunks old), and its
// chunks are removed.
func TestUploadTooSlow(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	repos.ChunkSize = 100
	p, head := pack(t)
	slow := &slowReader{r: p, clk: clk, by: manifest.MaxUpload + time.Second}
	_, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, slow, repo.PushOptions{})
	var pe *repo.PackError
	if !errors.As(err, &pe) || !errors.Is(err, repo.ErrUploadTooSlow) {
		t.Fatalf("slow push = %v, want ErrUploadTooSlow", err)
	}
	if ks := keys(t, repos.Store, "repos/r/"); len(ks) != 0 {
		t.Fatalf("slow push left %v", ks)
	}
}

func TestGCChunks(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	repos.ChunkSize = 100
	commit(t, repos, "r", "a", "1")

	// An unlisted pack: stored with its chunks, never listed.
	p, _ := pack(t)
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	orphan, _, err := snap.WritePack(ctx, p)
	snap.Close()
	if err != nil {
		t.Fatal(err)
	}
	// An abandoned upload: chunks, no descriptor.
	abandoned := "0123456789abcdef"
	for i := range 3 {
		repos.Store.Put(ctx, manifest.ChunkKey("r", abandoned, i), strings.NewReader("x"), store.Condition{})
	}
	// Another repository's keys under this one's chunk prefix.
	commit(t, repos, "r/chunks", "f", "x")
	before := len(keys(t, repos.Store, manifest.ChunkPrefix("r", "")))

	rep, err := repos.GC(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Deleted) != 0 || rep.Young != 1 || rep.Listed != 1 || rep.Uploading != 1 || len(rep.Abandoned) != 0 {
		t.Fatalf("young GC: %+v", rep)
	}
	if n := len(keys(t, repos.Store, manifest.ChunkPrefix("r", ""))); n != before {
		t.Fatalf("young GC deleted chunks: %d left of %d", n, before)
	}

	clk.add(manifest.GCGrace + time.Minute)
	rep, err = repos.GC(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Deleted) != 1 || rep.Deleted[0] != orphan || rep.Listed != 1 ||
		len(rep.Abandoned) != 1 || rep.Abandoned[0] != abandoned {
		t.Fatalf("GC: %+v, want %s deleted and %s abandoned", rep, orphan, abandoned)
	}
	// Left: the listed pack's chunks, and the other repository's objects.
	m, _, _ := manifest.Load(ctx, repos.Store, "r")
	listed := m.Packs[0]
	for _, k := range keys(t, repos.Store, manifest.ChunkPrefix("r", "")) {
		if !strings.HasPrefix(k, manifest.ChunkPrefix("r", listed[len(listed)-16:])) &&
			!strings.HasPrefix(k, "repos/r/chunks/manifest.json") &&
			!strings.HasPrefix(k, "repos/r/chunks/chunks/") &&
			!strings.HasPrefix(k, "repos/r/chunks/packs/") {
			t.Errorf("GC left %s", k)
		}
	}
	if _, err := coldOpen(t, repos.Store, "r"); err != nil {
		t.Fatal(err)
	}
	if s, err := coldOpen(t, repos.Store, "r/chunks"); err != nil || !s.Exists() {
		t.Fatalf("r/chunks after GC of r: %v", err)
	}
}
