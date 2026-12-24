package repo_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/testenv"
)

// A repository built from many pushes is consolidated into one pack by
// garbage collection while pushes continue; a request that opened before
// still reads every object, as the retired packs are kept for the grace
// period, and deleted after it; and the result clones into a valid pack.
func TestConsolidate(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	src := testenv.GitRepo(t)
	push := func(i int, prev string) string {
		t.Helper()
		c := testenv.Commit(t, src, fmt.Sprint(i), map[string]string{
			"shared": strings.Repeat("a line every version shares\n", 50) + fmt.Sprint(i), fmt.Sprintf("f%d", i): fmt.Sprint(i),
		})
		revs := c
		if prev != "" {
			revs += " ^" + prev
		}
		cmd := exec.Command("sh", "-c", "git rev-list --objects "+revs+" | git pack-objects --stdout --delta-base-offset")
		cmd.Dir = src
		var pack bytes.Buffer
		cmd.Stdout = &pack
		if err := cmd.Run(); err != nil {
			t.Error(err)
			return c
		}
		old := oid.ID{}
		if prev != "" {
			old = oid.MustParseAny(prev)
		}
		res, err := repos.Push(ctx, "r", []repo.Command{{Old: old, New: oid.MustParseAny(c), Ref: "refs/heads/main"}}, &pack, repo.PushOptions{})
		if err != nil || res[0].Err != "" {
			t.Errorf("push %d: %+v, %v", i, res, err)
		}
		return c
	}
	var commits []string
	prev := ""
	for i := range 12 {
		prev = push(i, prev)
		commits = append(commits, prev)
	}
	before, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	if len(before.Manifest.Packs) != 12 {
		t.Fatalf("%d packs before, want 12", len(before.Manifest.Packs))
	}

	// The packs are old (past the grace period) when consolidation retires
	// them: only their retirement then keeps them for the request above.
	clk.add(manifest.GCGrace + time.Hour)

	// Collect, which consolidates, while pushes continue.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p := prev
		for i := 12; i < 16; i++ {
			p = push(i, p)
			commits = append(commits, p)
		}
	}()
	rep, err := repos.GC(ctx, "r")
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if rep.Consolidated < 12 {
		t.Fatalf("GC consolidated %d packs, want at least the 12 listed before", rep.Consolidated)
	}
	after, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	// The consolidated pack, and whatever was pushed after it read the
	// list: at most the four pushes made meanwhile.
	if n := len(after.Manifest.Packs); n > 5 {
		t.Fatalf("%d packs after consolidating, want at most 5", n)
	}
	for _, c := range commits {
		if !after.Has(oid.MustParseAny(c)) {
			t.Fatalf("commit %s lost by consolidation", c)
		}
	}

	// The request that opened before still reads everything, after a
	// collection within the grace period: the retired packs, old as they
	// are, are kept.
	if rep.Retired < 12 || len(rep.Deleted) != 0 {
		t.Fatalf("GC that consolidated: %+v; want the 12 retired packs kept", rep)
	}
	clk.add(time.Hour)
	if rep, err = repos.GC(ctx, "r"); err != nil || rep.Retired < 12 || len(rep.Deleted) != 0 {
		t.Fatalf("GC within the grace period: %+v, %v; want the retired packs kept", rep, err)
	}
	for _, c := range commits[:12] {
		if _, err := before.Resolve(c); err != nil {
			t.Fatalf("a request opened before consolidating cannot read %s: %v", c, err)
		}
	}

	// After the grace period they go.
	clk.add(manifest.GCGrace)
	if rep, err = repos.GC(ctx, "r"); err != nil || len(rep.Deleted) < 12 {
		t.Fatalf("GC after the grace period: %+v, %v; want the 12 retired packs deleted", rep, err)
	}
	fresh, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	plan, err := fresh.PlanFetch(&repo.FetchRequest{Wants: []oid.ID{oid.MustParseAny(commits[len(commits)-1])}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := fresh.WritePlan(&out, plan); err != nil {
		t.Fatal(err)
	}
	gitIndex(t, out.Bytes()) // a valid pack, with every object
}
