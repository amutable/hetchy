package repo_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// pack builds a pack of everything in a local repository and returns it
// and the head commit.
func pack(t *testing.T) (*os.File, oid.ID) {
	src := testenv.GitRepo(t)
	head := testenv.Commit(t, src, "one", map[string]string{"a": "1", "d/b": "2"})
	cmd := exec.Command("sh", "-c", "git rev-list --objects --all | git pack-objects --stdout > "+filepath.Join(src, "p.pack"))
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	f, err := os.Open(filepath.Join(src, "p.pack"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, oid.MustParseAny(head)
}

func TestPushThenRead(t *testing.T) {
	ctx := context.Background()
	repos := &repo.Repos{Store: memstore.New()}
	p, head := pack(t)
	res, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, p, repo.PushOptions{})
	if err != nil || res[0].Err != "" {
		t.Fatalf("Push = %+v, %v", res, err)
	}
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if len(snap.Manifest.Packs) != 1 {
		t.Fatalf("manifest lists packs %v", snap.Manifest.Packs)
	}
	if !snap.Has(head) {
		_, err := snap.Commit(head)
		t.Fatalf("snapshot lacks the pushed commit: %v", err)
	}
	// A second Repos with a cold cache reads the same.
	cold := &repo.Repos{Store: repos.Store}
	snap2, err := cold.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer snap2.Close()
	if !snap2.Has(head) {
		t.Fatal("cold snapshot lacks the pushed commit")
	}
}

func TestPushCommands(t *testing.T) {
	ctx := context.Background()
	repos := &repo.Repos{Store: memstore.New()}
	p, head := pack(t)
	stale := oid.MustParseAny(strings.Repeat("0", 63) + "1")
	missing := oid.MustParseAny(strings.Repeat("1", 64))
	sha1ID := oid.MustParseAny(strings.Repeat("2", 40))
	res, err := repos.Push(ctx, "r", []repo.Command{
		{New: head, Ref: "refs/heads/main"},
		{New: head, Ref: "refs/tags/v1"},
		{New: missing, Ref: "refs/heads/ghost"},
		{New: head, Ref: "refs/heads/bad..name"},
		{New: sha1ID, Ref: "refs/heads/other-format"},
	}, p, repo.PushOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"", "", "missing necessary objects", "invalid ref name",
		"object id " + sha1ID.String() + " is not sha256, this repository's object format"}
	for i, r := range res {
		if r.Err != want[i] {
			t.Errorf("%s: %q, want %q", r.Ref, r.Err, want[i])
		}
	}

	// Atomic: one stale command means nothing is applied.
	res, err = repos.Push(ctx, "r", []repo.Command{
		// Delete main: valid on its own.
		{Old: head, Ref: "refs/heads/main"},
		// Stale: x does not exist.
		{Old: stale, New: head, Ref: "refs/heads/x"},
	}, nil, repo.PushOptions{Atomic: true})
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Err != "atomic push failed" || res[1].Err != "fetch first" {
		t.Fatalf("atomic results %+v", res)
	}
	snap, _ := repos.Open(ctx, "r")
	defer snap.Close()
	if _, ok := snap.Ref("refs/heads/main"); !ok {
		t.Fatal("atomic push deleted main although another command failed")
	}
	if snap.Manifest.Head != "refs/heads/main" {
		t.Fatalf("HEAD = %q", snap.Manifest.Head)
	}

	// Creating a ref that exists is refused.
	res, _ = repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, nil, repo.PushOptions{})
	if res[0].Err != "already exists" {
		t.Fatalf("create over existing: %+v", res)
	}
}

func TestValidName(t *testing.T) {
	for name, ok := range map[string]bool{
		"r": true, "team/project": true, "a.b_c-d": true,
		"": false, "../x": false, "a//b": false, ".hidden": false, "x.git": false,
		"x.lock": false, "a/b/c/d/e/f/g/h/i": false, "sp ace": false,
	} {
		if repo.ValidName(name) != ok {
			t.Errorf("ValidName(%q) = %v, want %v", name, !ok, ok)
		}
	}
}
