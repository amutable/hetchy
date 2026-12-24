package repo_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// clock is a settable time shared by a store and its repositories.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

func newClockedRepos(t *testing.T) (*repo.Repos, *clock) {
	c := &clock{t: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)}
	s := memstore.New()
	s.Now = c.now
	return &repo.Repos{Store: s, Now: c.now}, c
}

func commit(t *testing.T, repos *repo.Repos, name, path, content string) {
	t.Helper()
	_, err := repos.Commit(context.Background(), name, repo.CommitRequest{
		Branch: "main", Message: "m", Author: repo.Signature{Name: "a", Email: "a@example.com"},
		Changes: []repo.Change{{Path: path, Content: []byte(content)}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func packCount(t *testing.T, s store.Store, name string) int {
	n := 0
	s.List(context.Background(), "repos/"+name+"/packs/", func(o store.Object) error {
		if strings.HasSuffix(o.Key, ".chunks") { // one descriptor a pack
			n++
		}
		return nil
	})
	return n
}

func TestGC(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	commit(t, repos, "r", "a", "1")
	commit(t, repos, "r", "b", "2")

	// A push that lost: its pack is stored but never listed.
	p, head := pack(t)
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	orphan, _, err := snap.WritePack(ctx, p)
	snap.Close()
	if err != nil {
		t.Fatal(err)
	}
	if n := packCount(t, repos.Store, "r"); n != 3 {
		t.Fatalf("%d packs before GC, want 3", n)
	}

	// Too young to collect: a request may still list it.
	rep, err := repos.GC(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Deleted) != 0 || rep.Young != 1 || rep.Listed != 2 {
		t.Fatalf("young GC: %+v", rep)
	}

	clk.add(manifest.GCGrace + time.Minute)
	rep, err = repos.GC(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Deleted) != 1 || rep.Deleted[0] != orphan || rep.Listed != 2 {
		t.Fatalf("GC: %+v, want %s deleted", rep, orphan)
	}
	if n := packCount(t, repos.Store, "r"); n != 2 {
		t.Fatalf("%d packs after GC, want 2", n)
	}

	// The repository reads as before, from a cold cache.
	cold := &repo.Repos{Store: repos.Store}
	s2, err := cold.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err := s2.Resolve("main~1"); err != nil {
		t.Fatal(err)
	}
	if s2.Has(head) {
		t.Fatal("the orphan pack's commit is readable")
	}
}

// A write whose pack upload began longer ago than the request deadline is
// refused: past it, GC may judge the pack old.
func TestWriteAfterDeadlineRefused(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	start := clk.now()
	clk.add(manifest.MaxUpdate + time.Second)
	_, err := manifest.UpdateSince(ctx, repos.Store, "r", start, clk.now, func(m *manifest.Manifest) error {
		m.Packs = append(m.Packs, "pack-x")
		return nil
	})
	if !errors.Is(err, manifest.ErrTooSlow) {
		t.Fatalf("UpdateSince past the deadline = %v, want ErrTooSlow", err)
	}
}

func TestListRepos(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	for _, n := range []string{"a", "team/b", "team/b/packs"} {
		commit(t, repos, n, "f", n)
	}
	got, err := repos.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "a" || got[1] != "team/b" || got[2] != "team/b/packs" {
		t.Fatalf("List = %v", got)
	}
	// GC of team/b must not touch team/b/packs, whose keys share its prefix.
	rep, err := repos.GC(ctx, "team/b")
	if err != nil || rep.Listed != 1 || len(rep.Deleted) != 0 || rep.Young != 0 {
		t.Fatalf("GC team/b = %+v, %v", rep, err)
	}
}

func TestCacheEviction(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	repos.CacheMaxBytes = 1 // evict everything not in use
	commit(t, repos, "r", "a", "1")
	commit(t, repos, "r", "b", "2")
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if _, err := snap.Resolve("main~1"); err != nil {
		t.Fatalf("reading with an evicting cache: %v", err)
	}
}
