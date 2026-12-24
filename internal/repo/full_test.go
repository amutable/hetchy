package repo_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/testenv"
)

// A full clone of a repository whose packs share objects sends each object
// once, and everything any ref reaches.
func TestFullCloneAcrossPacks(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	repos.ChunkSize = 256
	src := testenv.GitRepo(t)
	// Many nearly identical files, so packs are mostly deltas.
	files := func(version string) map[string]string {
		m := map[string]string{}
		for i := range 20 {
			m[fmt.Sprintf("f/%02d", i)] = strings.Repeat("a line every file shares\n", 60) + fmt.Sprintf("file %d\n", i) + version
		}
		return m
	}
	one := files("")
	one["a"], one["d/b"] = strings.Repeat("a\n", 100), "2"
	first := testenv.Commit(t, src, "one", one)
	packOf := func(revs string) []byte {
		cmd := exec.Command("sh", "-c", "git rev-list --objects "+revs+" | git pack-objects --stdout --delta-base-offset")
		cmd.Dir = src
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	if _, err := repos.Push(ctx, "r", []repo.Command{{New: oid.MustParseAny(first), Ref: "refs/heads/main"}},
		bytes.NewReader(packOf(first)), repo.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	// A second pack holding every object of the first again, and more.
	two := files("changed\n")
	two["a"], two["c"] = strings.Repeat("a\n", 100)+"b\n", "3"
	second := testenv.Commit(t, src, "two", two)
	if _, err := repos.Push(ctx, "r", []repo.Command{{New: oid.MustParseAny(second), Ref: "refs/heads/next"}},
		bytes.NewReader(packOf(second)), repo.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	// A third holding only its own tree's objects, half of them unchanged
	// from the second: packs are copied newest first, so the second's are
	// then skipped here and there, and its offset deltas cross skipped
	// entries and land at new distances.
	three := files("changed\n")
	for i := 0; i < 20; i += 2 {
		three[fmt.Sprintf("f/%02d", i)] += "again\n"
	}
	three["a"], three["c"] = two["a"], two["c"]
	third := testenv.Commit(t, src, "three", three)
	if _, err := repos.Push(ctx, "r", []repo.Command{{New: oid.MustParseAny(third), Ref: "refs/heads/third"}},
		bytes.NewReader(packOf("--no-walk "+third)), repo.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	snap, err := coldOpen(t, repos.Store, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Manifest.Packs) != 3 {
		t.Fatalf("%d packs, want 3", len(snap.Manifest.Packs))
	}
	plan, err := snap.PlanFetch(&repo.FetchRequest{Wants: []oid.ID{oid.MustParseAny(first)}})
	if err != nil || !plan.All {
		t.Fatalf("a full clone is not planned as one: %+v, %v", plan, err)
	}
	var out bytes.Buffer
	if err := snap.WritePlan(&out, plan); err != nil {
		t.Fatal(err)
	}
	listing := gitIndex(t, out.Bytes())
	want, _ := exec.Command("sh", "-c", "cd "+src+" && git rev-list --objects --all | wc -l").Output()
	if got := strings.Count(listing, "\n") - strings.Count(listing, "chain length") - 2; got != atoi(t, strings.TrimSpace(string(want))) {
		t.Fatalf("%d objects sent, the repository has %s:\n%s", got, want, listing)
	}
}

func atoi(t *testing.T, s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			t.Fatalf("not a number: %q", s)
		}
		n = n*10 + int(c-'0')
	}
	return n
}
