package repo_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/testenv"
)

// noise is n bytes that compress little, the same for the same seed.
func noise(seed uint64, n int) string {
	rng := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, n*3/4)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return base64.StdEncoding.EncodeToString(b)
}

// Consolidation merges small packs and leaves a pack far larger than them
// as it is, until they grow past a KeepLargeRatio-th of it; then
// it merges all of them, the large one too.
func TestConsolidateKeepsLargePack(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	src := testenv.GitRepo(t)
	prev := ""
	var commits []string
	push := func(i int, files map[string]string) {
		t.Helper()
		c := testenv.Commit(t, src, fmt.Sprint(i), files)
		revs := c
		if prev != "" {
			revs += " ^" + prev
		}
		cmd := exec.Command("sh", "-c", "git rev-list --objects "+revs+" | git pack-objects --stdout --delta-base-offset")
		cmd.Dir = src
		pack, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		old := oid.ID{}
		if prev != "" {
			old = oid.MustParseAny(prev)
		}
		res, err := repos.Push(ctx, "r", []repo.Command{{Old: old, New: oid.MustParseAny(c), Ref: "refs/heads/main"}},
			bytes.NewReader(pack), repo.PushOptions{})
		if err != nil || res[0].Err != "" {
			t.Fatalf("push %d: %+v, %v", i, res, err)
		}
		prev = c
		commits = append(commits, c)
	}
	packs := func() []string {
		t.Helper()
		s, err := repos.Open(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		return s.Manifest.Packs
	}
	checkAll := func() {
		t.Helper()
		s, err := repos.Open(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range commits {
			if !s.Has(oid.MustParseAny(c)) {
				t.Fatalf("commit %s lost", c)
			}
		}
		plan, err := s.PlanFetch(&repo.FetchRequest{Wants: []oid.ID{oid.MustParseAny(prev)}})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := s.WritePlan(&out, plan); err != nil {
			t.Fatal(err)
		}
		gitIndex(t, out.Bytes())
	}

	// One large push, then nine small ones: more than ConsolidateAbove.
	push(0, map[string]string{"large": noise(1, 400<<10)})
	large := packs()[0]
	for i := 1; i <= 9; i++ {
		push(i, map[string]string{fmt.Sprintf("small%d", i): fmt.Sprint(i)})
	}
	clk.add(manifest.GCGrace + time.Hour)
	rep, err := repos.GC(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	after := packs()
	if rep.Consolidated != 9 || len(after) != 2 || after[1] != large {
		t.Fatalf("consolidated %d packs into %v; want the 9 small ones merged ahead of the large %s", rep.Consolidated, after, large)
	}
	s, _ := repos.Open(ctx, "r")
	if _, retired := s.Manifest.Retired[large]; retired {
		t.Fatal("the large pack was retired, though kept")
	}
	checkAll()

	// Small pushes outgrowing a quarter of it: then all are merged.
	for i := 10; i <= 18; i++ {
		push(i, map[string]string{fmt.Sprintf("medium%d", i): noise(uint64(i), 20<<10)})
	}
	clk.add(manifest.GCGrace + time.Hour)
	if rep, err = repos.GC(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	after = packs()
	if len(after) != 1 || slices.Contains(after, large) {
		t.Fatalf("after the small packs outgrew a quarter of the large one: %v (consolidated %d); want one pack, the large one merged too", after, rep.Consolidated)
	}
	checkAll()
}
