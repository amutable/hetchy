package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// chunkCounter counts the reads of packs' chunks.
type chunkCounter struct {
	store.Store
	reads atomic.Int64
}

func (c *chunkCounter) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	if strings.Contains(key, "/chunks/") {
		c.reads.Add(1)
	}
	return c.Store.GetRange(ctx, key, off, n)
}

// graphHistory makes a repository of format f with a line of commits, a
// merge of two branches, and an octopus merge of three, and returns its
// directory, its head, and the octopus.
func graphHistory(t *testing.T, f oid.Format) (dir string, head, octopus oid.ID) {
	dir = testenv.GitRepoFormat(t, f.String())
	for i := range 20 {
		testenv.Commit(t, dir, fmt.Sprint(i), map[string]string{"f": fmt.Sprint(i)})
	}
	for _, b := range []string{"a", "b", "c"} {
		testenv.Git(t, dir, "checkout", "-q", "-b", b, "main~5")
		testenv.Commit(t, dir, b, map[string]string{b: b})
	}
	testenv.Git(t, dir, "checkout", "-q", "main")
	testenv.Git(t, dir, "merge", "-q", "--no-ff", "--no-edit", "a")
	testenv.Git(t, dir, "merge", "-q", "--no-ff", "--no-edit", "b", "c")
	octopus = oid.MustParseAny(testenv.Git(t, dir, "rev-parse", "HEAD"))
	head = oid.MustParseAny(testenv.Commit(t, dir, "after", map[string]string{"f": "after"}))
	return dir, head, octopus
}

func pushAll(t *testing.T, repos *Repos, dir string, head oid.ID) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "git rev-list --objects --all | git pack-objects --stdout --delta-base-offset")
	cmd.Dir = dir
	pack, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	res, err := repos.Push(context.Background(), "r", []Command{{New: head, Ref: "refs/heads/main"}}, bytes.NewReader(pack), PushOptions{})
	if err != nil || res[0].Err != "" {
		t.Fatalf("Push = %+v, %v", res, err)
	}
}

// A pushed pack's graph has every commit with at most two parents, each
// as the commit object says; an octopus merge is read from the pack.
func TestCommitGraph(t *testing.T) {
	ctx := context.Background()
	for _, f := range []oid.Format{oid.SHA256, oid.SHA1} {
		t.Run(f.String(), func(t *testing.T) {
			dir, head, octopus := graphHistory(t, f)
			repos := &Repos{Store: memstore.New(), DefaultObjectFormat: f}
			pushAll(t, repos, dir, head)
			snap, err := repos.Open(ctx, "r")
			if err != nil {
				t.Fatal(err)
			}
			p := snap.Storer.packs[0]
			if p.graph == nil {
				t.Fatal("the pack has no commit graph")
			}
			all := strings.Fields(testenv.Git(t, dir, "rev-list", "--all"))
			if got := p.graph.count; got != int64(len(all)-1) {
				t.Errorf("graph holds %d commits, want %d (all but the octopus)", got, len(all)-1)
			}
			merges := 0
			for _, s := range all {
				id := oid.MustParseAny(s)
				data, err := snap.objectOf(plumbing.CommitObject, id)
				if err != nil {
					t.Fatal(err)
				}
				want, _ := gitobj.ParseCommit(f, data)
				rec, ok, err := p.graph.find(id)
				if err != nil {
					t.Fatal(err)
				}
				if id == octopus {
					if ok {
						t.Error("the octopus merge is in the graph")
					}
					if c, err := snap.commit(id); err != nil || len(c.Parents) != 3 {
						t.Errorf("octopus read from the pack: %+v, %v", c, err)
					}
					continue
				}
				if !ok {
					t.Errorf("commit %s is not in the graph", id)
					continue
				}
				got := rec.commit()
				if got.Tree != want.Tree || fmt.Sprint(got.Parents) != fmt.Sprint(want.Parents) ||
					!got.Committer.When.Equal(want.Committer.When) {
					t.Errorf("commit %s: graph %+v, object %+v", id, got, want)
				}
				if len(got.Parents) == 2 {
					merges++
				}
			}
			if merges != 1 {
				t.Errorf("%d two-parent merges in the graph, want 1", merges)
			}
		})
	}
}

// Walking history on an instance that has read nothing reads the graph,
// not the pack: the whole history's commits, and painting a fetch, read no
// chunk.
func TestWalkReadsNoPack(t *testing.T) {
	ctx := context.Background()
	dir, head, octopus := graphHistory(t, oid.SHA256)
	s := memstore.New()
	pushAll(t, &Repos{Store: s}, dir, head)
	counter := &chunkCounter{Store: s}
	cold := &Repos{Store: counter}
	snap, err := cold.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range strings.Fields(testenv.Git(t, dir, "rev-list", "--all")) {
		if id := oid.MustParseAny(s); id != octopus {
			if _, err := snap.commit(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	client := oid.MustParseAny(testenv.Git(t, dir, "rev-parse", "main~8"))
	if _, err := snap.paint([]oid.ID{oid.MustParseAny(testenv.Git(t, dir, "rev-parse", "main~4"))}, []oid.ID{client}, snap.commit); err != nil {
		t.Fatal(err)
	}
	if n := counter.reads.Load(); n != 0 {
		t.Errorf("walking history read the pack's chunks %d times", n)
	}
}

// A descriptor that names no commit graph, or no object format, is
// refused: every pack has both.
func TestDescriptorIncompleteRefused(t *testing.T) {
	for _, field := range []string{"graph", "objectFormat"} {
		t.Run(field, func(t *testing.T) { descriptorWithout(t, field) })
	}
}

func descriptorWithout(t *testing.T, field string) {
	ctx := context.Background()
	dir, head, _ := graphHistory(t, oid.SHA256)
	s := memstore.New()
	repos := &Repos{Store: s}
	pushAll(t, repos, dir, head)
	snap, _ := repos.Open(ctx, "r")
	pack := snap.Manifest.Packs[0]
	key := manifest.PackKey("r", pack, "chunks")
	b, ver, err := store.ReadAll(ctx, s, key)
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	json.Unmarshal(b, &d)
	delete(d, field)
	b, _ = json.Marshal(d)
	if _, err := s.Put(ctx, key, bytes.NewReader(b), store.Condition{IfMatch: ver.Version}); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Repos{Store: s}).Open(ctx, "r"); err == nil {
		t.Fatalf("a descriptor without %s opened", field)
	}
}

// A graph that does not belong to its pack, or does not hold together, is
// refused when the pack is opened.
func TestGraphChecked(t *testing.T) {
	ctx := context.Background()
	dir, head, _ := graphHistory(t, oid.SHA1)
	s := memstore.New()
	pushAll(t, &Repos{Store: s, DefaultObjectFormat: oid.SHA1}, dir, head)
	snap, _ := (&Repos{Store: s}).Open(ctx, "r")
	key := manifest.PackKey("r", snap.Manifest.Packs[0], "graph")
	b, _, err := store.ReadAll(ctx, s, key)
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(b)
	bad[20] ^= 1 // the pack's checksum, in the header
	s.Put(ctx, key, bytes.NewReader(bad), store.Condition{})
	if _, err := (&Repos{Store: s}).Open(ctx, "r"); err == nil || !strings.Contains(err.Error(), "commit graph") {
		t.Fatalf("a graph naming another pack opened: %v", err)
	}
}

// FuzzGraph reads arbitrary bytes as a commit graph: loading must refuse
// what does not hold together, and lookups in what loads must not panic.
func FuzzGraph(f *testing.F) {
	rec := graphRecord{id: oid.Compute(oid.SHA1, "commit", []byte("c")), tree: oid.Compute(oid.SHA1, "tree", nil), when: 1700000000}
	sum := oid.Sum(oid.SHA1, []byte("pack"))
	var g bytes.Buffer
	g.Write(graphMagic)
	g.Write([]byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1})
	g.Write(sum.Bytes())
	for i := range 256 {
		c := uint32(0)
		if i >= int(rec.id.Byte(0)) {
			c = 1
		}
		g.Write([]byte{byte(c >> 24), byte(c >> 16), byte(c >> 8), byte(c)})
	}
	b := make([]byte, graphRecLen(oid.SHA1))
	rec.put(b, oid.SHA1)
	g.Write(b)
	f.Add(g.Bytes())
	f.Fuzz(func(t *testing.T, data []byte) {
		r := &Repos{Store: memstore.New()}
		r.Store.Put(context.Background(), "g", bytes.NewReader(data), store.Condition{})
		or := &objectReader{context.Background(), r, "g", int64(len(data)), 64}
		head, err := loadGraphHead(or, sum.String(), oid.SHA1)
		if err != nil {
			return
		}
		cg := &commitGraph{head, or}
		cg.find(rec.id)
		cg.find(oid.Compute(oid.SHA1, "commit", data))
	})
}
