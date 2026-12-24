package repo_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

// history makes a local repository of the given format, dated so that its
// ids are always the same: deltas worth making, a merge of two branches and
// one of three, and annotated and plain tags. It returns its refs too.
func history(t *testing.T, format string) (dir string, refs []repo.Command) {
	t.Helper()
	dir = testenv.GitRepoFormat(t, format)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	commitAt := func(msg string, files map[string]string) {
		day = day.Add(time.Hour)
		testenv.CommitAt(t, dir, msg, day, files)
	}
	lines := strings.Repeat("a line that stays the same\n", 60)
	for i := range 8 {
		commitAt(fmt.Sprint(i), map[string]string{"dir/deep/f.txt": lines + fmt.Sprint(i), fmt.Sprintf("n%d", i): noise(uint64(i), 300)})
	}
	testenv.Git(t, dir, "tag", "plain")
	for _, b := range []string{"a", "b", "c"} {
		testenv.Git(t, dir, "checkout", "-q", "-b", b, "main~3")
		commitAt(b, map[string]string{b: b})
	}
	testenv.Git(t, dir, "checkout", "-q", "main")
	for _, m := range [][]string{{"a"}, {"b", "c"}} {
		testenv.Git(t, dir, append([]string{"merge", "-q", "--no-ff", "-m", "merge"}, m...)...)
	}
	testenv.Git(t, dir, "tag", "-a", "-m", "a release", "v1")
	return dir, refsOf(t, dir)
}

func refsOf(t *testing.T, dir string) (refs []repo.Command) {
	t.Helper()
	for _, l := range strings.Split(testenv.Git(t, dir, "for-each-ref", "--format=%(objectname) %(refname)"), "\n") {
		id, ref, _ := strings.Cut(l, " ")
		refs = append(refs, repo.Command{New: oid.MustParseAny(id), Ref: ref})
	}
	return refs
}

// stocked returns repositories holding "r", of the given format, in two
// packs of several chunks: a push of all of history, and an API commit.
func stocked(t *testing.T, format string) (*repo.Repos, *clock, string) {
	t.Helper()
	dir, refs := history(t, format)
	repos, clk := newClockedRepos(t)
	repos.ChunkSize = 1500
	repos.SpillBytes = 1 << 10 // so that indexing spills
	pushRefs(t, repos, "r", dir, refs, "--delta-base-offset")
	commit(t, repos, "r", "added", "by the API")
	return repos, clk, dir
}

func pushRefs(t *testing.T, repos *repo.Repos, name, dir string, refs []repo.Command, flags string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "git rev-list --objects --all | git -c pack.threads=1 pack-objects -q --stdout "+flags)
	cmd.Dir = dir
	pack, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	f := refs[0].New.Format()
	res, err := repos.Push(context.Background(), name, refs, bytes.NewReader(pack), repo.PushOptions{ObjectFormat: f})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Err != "" {
			t.Fatalf("push of %s: %s", r.Ref, r.Err)
		}
	}
}

func check(t *testing.T, repos *repo.Repos, name string, rebuild bool) *repo.CheckReport {
	t.Helper()
	// As a command does: nothing cached from before.
	cold := &repo.Repos{Store: repos.Store, Now: repos.Now, ChunkSize: repos.ChunkSize, SpillBytes: repos.SpillBytes}
	run := cold.Check
	if rebuild {
		run = cold.Rebuild
	}
	rep, err := run(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// change rewrites an object, or with fn nil deletes it.
func change(t *testing.T, s store.Store, key string, fn func([]byte) []byte) {
	t.Helper()
	ctx := context.Background()
	b, _, err := store.ReadAll(ctx, s, key)
	if err != nil {
		t.Fatal(err)
	}
	if fn == nil {
		err = s.Delete(ctx, key)
	} else {
		_, err = s.Put(ctx, key, bytes.NewReader(fn(bytes.Clone(b))), store.Condition{})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// fileAt returns the content of a file at a revision.
func fileAt(t *testing.T, snap *repo.Snapshot, rev, path string) string {
	t.Helper()
	id, err := snap.Resolve(rev)
	if err != nil {
		t.Fatal(err)
	}
	_, rc, err := snap.Blob(id, path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func flip(b []byte) []byte     { b[len(b)/2] ^= 0x10; return b }
func truncate(b []byte) []byte { return b[:len(b)-1] }
func extend(b []byte) []byte   { return append(b, 0) }

// A sound repository checks as such, in either format, and checking changes
// nothing stored.
func TestCheckSound(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		repos, _, _ := stocked(t, format)
		before := contents(t, repos.Store)
		rep := check(t, repos, "r", false)
		if !rep.OK || len(rep.Problems) != 0 || rep.Packs != 2 || rep.Objects < 40 || rep.Refs != 6 {
			t.Errorf("%s: %+v", format, rep)
		}
		if !maps.Equal(before, contents(t, repos.Store)) {
			t.Errorf("%s: checking changed what is stored", format)
		}
	}
}

// Everything stored of a pack but its chunks can be lost or damaged, is
// found to be, and is made again; the repository then holds what it did, and
// the damaged pack is collected like any other.
func TestRebuild(t *testing.T) {
	ctx := context.Background()
	for _, ext := range []string{"idx", "entries", "graph", "chunks"} {
		for how, fn := range map[string]func([]byte) []byte{"deleted": nil, "flipped": flip, "truncated": truncate, "extended": extend} {
			t.Run(ext+" "+how, func(t *testing.T) {
				format := map[bool]string{true: "sha1", false: "sha256"}[how == "flipped"]
				repos, clk, _ := stocked(t, format)
				snap, err := repos.Open(ctx, "r")
				if err != nil {
					t.Fatal(err)
				}
				pack := snap.Manifest.Packs[1] // the push's
				key := manifest.PackKey("r", pack, ext)
				if ext == "chunks" && how == "extended" {
					fn = func(b []byte) []byte { return bytes.Replace(b, []byte(`"size":1500`), []byte(`"size":1501`), 1) }
				}
				change(t, repos.Store, key, fn)

				rep := check(t, repos, "r", false)
				if rep.OK || rep.Problems[0].Object != key || !rep.Problems[0].Rebuildable || rep.Problems[0].Rebuilt {
					t.Fatalf("Check = %+v, want a rebuildable problem with %s", rep, key)
				}
				rep = check(t, repos, "r", true)
				if !rep.OK || rep.Problems[0].Object != key || !rep.Problems[0].Rebuilt {
					t.Fatalf("Rebuild = %+v", rep)
				}
				if rep = check(t, repos, "r", false); !rep.OK || len(rep.Problems) != 0 {
					t.Fatalf("Check after rebuilding = %+v", rep)
				}
				after, err := coldOpen(t, repos.Store, "r")
				if err != nil {
					t.Fatal(err)
				}
				if len(after.Manifest.Packs) != 2 || after.Manifest.Packs[0] != snap.Manifest.Packs[0] || after.Manifest.Packs[1] == pack ||
					!maps.Equal(after.Manifest.Refs, snap.Manifest.Refs) {
					t.Fatalf("the manifest after rebuilding: %+v", after.Manifest)
				}
				clk.add(manifest.GCGrace + time.Hour)
				gc, err := repos.GC(ctx, "r")
				if err != nil || len(keys(t, repos.Store, "repos/r/")) != len(contentsOf(t, repos.Store, after.Manifest.Packs))+1 {
					t.Fatalf("GC = %+v, %v; left %v", gc, err, keys(t, repos.Store, "repos/r/"))
				}
			})
		}
	}
}

// contentsOf lists the objects of the packs named.
func contentsOf(t *testing.T, s store.Store, packs []string) (all []string) {
	for _, p := range packs {
		all = append(all, keys(t, s, "repos/r/packs/"+p+".")...)
		all = append(all, keys(t, s, manifest.ChunkPrefix("r", p[strings.LastIndexByte(p, '-')+1:]))...)
	}
	return all
}

// Damage to a pack's own bytes is laid to the chunk it is in, is not said to
// be repairable, and rebuilding leaves everything as it is.
func TestLostChunk(t *testing.T) {
	for how, fn := range map[string]func([]byte) []byte{"deleted": nil, "flipped": flip, "truncated": truncate, "extended": extend} {
		t.Run(how, func(t *testing.T) {
			repos, _, _ := stocked(t, "sha256")
			snap, err := repos.Open(context.Background(), "r")
			if err != nil {
				t.Fatal(err)
			}
			pack := snap.Manifest.Packs[1]
			key := manifest.ChunkKey("r", pack[strings.LastIndexByte(pack, '-')+1:], 1)
			change(t, repos.Store, key, fn)
			change(t, repos.Store, manifest.PackKey("r", pack, "idx"), nil)
			before := contents(t, repos.Store)
			for _, rebuild := range []bool{false, true} {
				rep := check(t, repos, "r", rebuild)
				found := false
				for _, p := range rep.Problems {
					found = found || p.Object == key
					if p.Rebuildable || p.Rebuilt {
						t.Errorf("%+v, with a chunk lost", p)
					}
				}
				if rep.OK || !found {
					t.Errorf("rebuild %v: %+v, want a problem with %s", rebuild, rep, key)
				}
			}
			if !maps.Equal(before, contents(t, repos.Store)) {
				t.Error("rebuilding changed a repository it could not repair")
			}
		})
	}
}

// Refs and commits that lead nowhere are found.
func TestCheckRefs(t *testing.T) {
	ctx := context.Background()
	repos, clk, _ := stocked(t, "sha1")
	missing := strings.Repeat("ab", 20)
	if _, err := manifest.Update(ctx, repos.Store, "r", clk.now, func(m *manifest.Manifest) error {
		m.Refs["refs/heads/nowhere"] = missing
		m.Refs["refs/heads/other"] = strings.Repeat("ab", 32)
		m.Packs = m.Packs[:1] // the API's commit is there, not its parents
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rep := check(t, repos, "r", false)
	text := fmt.Sprint(rep.Problems)
	for _, want := range []string{"refs/heads/nowhere object " + missing, "refs/heads/other it names", "{commit ", "{refs/tags/v1 "} {
		if !strings.Contains(text, want) {
			t.Errorf("problems %s, want one with %q", text, want)
		}
	}
	if rep.OK {
		t.Error("reported as sound")
	}
	if _, err := repos.Check(ctx, "absent"); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("Check of a repository that is not there: %v", err)
	}
}

// What is exported is a Git repository with the same refs, whole by Git's
// own check, that Git clones.
func TestExport(t *testing.T) {
	ctx := context.Background()
	for _, format := range []string{"sha1", "sha256"} {
		repos, _, _ := stocked(t, format)
		dir := filepath.Join(t.TempDir(), "out")
		rep, err := repos.Export(ctx, "r", dir)
		if err != nil || !rep.OK || rep.Packs != 2 || rep.Refs != 6 {
			t.Fatalf("%s: Export = %+v, %v", format, rep, err)
		}
		snap, _ := repos.Open(ctx, "r")
		got := map[string]string{}
		for _, c := range refsOf(t, dir) {
			got[c.Ref] = c.New.String()
		}
		if !maps.Equal(got, snap.Manifest.Refs) {
			t.Errorf("%s: refs %v, want %v", format, got, snap.Manifest.Refs)
		}
		if out := testenv.Git(t, dir, "fsck", "--full", "--strict"); strings.Contains(out, "missing") || strings.Contains(out, "error") {
			t.Errorf("%s: git fsck: %s", format, out)
		}
		clone := filepath.Join(t.TempDir(), "clone")
		testenv.Git(t, dir, "clone", "-q", dir, clone)
		if b, err := os.ReadFile(filepath.Join(clone, "added")); err != nil || string(b) != "by the API" {
			t.Errorf("%s: cloned file: %q, %v", format, b, err)
		}
		if _, err := repos.Export(ctx, "r", dir); err == nil {
			t.Error("exported over what was there")
		}
	}
}

// An export carries on past damage: an index is left for Git to make, and a
// damaged pack set apart.
func TestExportDamaged(t *testing.T) {
	ctx := context.Background()
	repos, _, _ := stocked(t, "sha256")
	snap, _ := repos.Open(ctx, "r")
	pushed, added := snap.Manifest.Packs[1], snap.Manifest.Packs[0]
	change(t, repos.Store, manifest.PackKey("r", pushed, "idx"), flip)
	change(t, repos.Store, manifest.ChunkKey("r", added[strings.LastIndexByte(added, '-')+1:], 0), flip)
	dir := t.TempDir()
	rep, err := repos.Export(ctx, "r", dir)
	if err != nil || rep.OK || rep.Packs != 1 || len(rep.Problems) != 2 {
		t.Fatalf("Export = %+v, %v", rep, err)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "objects/pack/*.damaged")); len(m) != 1 {
		t.Errorf("damaged packs set apart: %v", m)
	}
	packs, _ := filepath.Glob(filepath.Join(dir, "objects/pack/*.pack"))
	testenv.Git(t, dir, "index-pack", packs[0])
	if typ := testenv.Git(t, dir, "cat-file", "-t", snap.Manifest.Refs["refs/tags/v1"]); typ != "tag" {
		t.Errorf("v1 is a %q", typ)
	}
}
