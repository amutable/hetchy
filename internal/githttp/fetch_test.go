package githttp_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

// history pushes a linear main of n commits a day apart (the oldest first)
// and returns the remote URL, the source directory and the commits.
func history(t *testing.T, s store.Store, n int) (string, string, []string) {
	srv := newServer(t, s, repo.AcceptNonFastForward)
	remote := srv.url + "/r.git"
	src := testenv.GitRepo(t)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var commits []string
	for i := range n {
		commits = append(commits, testenv.CommitAt(t, src, fmt.Sprintf("c%d", i), base.Add(time.Duration(i)*24*time.Hour),
			map[string]string{fmt.Sprintf("f%d.txt", i): strings.Repeat(fmt.Sprint(i), 100)}))
		if i == 1 {
			git(t, src, "tag", "-a", "v1", "-m", "v1")
		}
	}
	git(t, src, "push", "-q", remote, "main", "v1")
	return remote, src, commits
}

func count(t *testing.T, dir string) string {
	return git(t, dir, "rev-list", "--count", "HEAD")
}

// protocols runs f under each protocol version a client may speak: 2, the
// default, and 0 (Git before 2.26, or configured so), each on its own part
// of s, passing a git that asks for that version.
func protocols(t *testing.T, s store.Store, f func(t *testing.T, s store.Store, git func(dir string, args ...string) string)) {
	for _, v := range []string{"2", "0"} {
		t.Run("v"+v, func(t *testing.T) {
			f(t, testenv.Prefixed(s, "v"+v+"/"), func(dir string, args ...string) string {
				return git(t, dir, append([]string{"-c", "protocol.version=" + v}, args...)...)
			})
		})
	}
}

func TestShallow(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) { protocols(t, s, testShallow) })
}

func testShallow(t *testing.T, s store.Store, gitv func(dir string, args ...string) string) {
	remote, _, commits := history(t, s, 5)

	dst := filepath.Join(t.TempDir(), "c")
	gitv("", "clone", "-q", "--depth=1", remote, dst)
	if n := count(t, dst); n != "1" {
		t.Fatalf("--depth=1 clone has %s commits", n)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(dst, ".git", "shallow"))); got != commits[4] {
		t.Fatalf(".git/shallow = %q, want %s", got, commits[4])
	}
	gitv(dst, "fetch", "-q", "--deepen=2")
	if n := count(t, dst); n != "3" {
		t.Fatalf("after --deepen=2: %s commits", n)
	}
	gitv(dst, "fetch", "-q", "--unshallow")
	if n := count(t, dst); n != "5" {
		t.Fatalf("after --unshallow: %s commits", n)
	}
	if _, err := os.Stat(filepath.Join(dst, ".git", "shallow")); !os.IsNotExist(err) {
		t.Fatal("still shallow after --unshallow")
	}
	git(t, dst, "fsck", "--strict")

	// By date: c2 is 2026-01-03 12:00. (A bare date means that day at
	// the current time of day, to Git.)
	dst = filepath.Join(t.TempDir(), "since")
	gitv("", "clone", "-q", "--shallow-since=2026-01-03T00:00:00Z", remote, dst)
	if n := count(t, dst); n != "3" {
		t.Fatalf("--shallow-since clone has %s commits", n)
	}

	// Excluding a tag's history: v1 is at c1.
	dst = filepath.Join(t.TempDir(), "exclude")
	gitv("", "clone", "-q", "--shallow-exclude=v1", remote, dst)
	if n := count(t, dst); n != "3" {
		t.Fatalf("--shallow-exclude=v1 clone has %s commits", n)
	}

	// A shallow clone fetches new commits on top.
	dst = filepath.Join(t.TempDir(), "follow")
	gitv("", "clone", "-q", "--depth=2", remote, dst)
	up := filepath.Join(t.TempDir(), "up")
	git(t, "", "clone", "-q", remote, up)
	next := commit(t, up, "c5", map[string]string{"f5.txt": "5"})
	git(t, up, "push", "-q", "origin", "main")
	gitv(dst, "pull", "-q", "--ff-only")
	if got := git(t, dst, "rev-parse", "HEAD"); got != next {
		t.Fatalf("shallow pull: HEAD %s, want %s", got, next)
	}
	if n := count(t, dst); n != "3" {
		t.Fatalf("shallow clone after pull has %s commits, want 3", n)
	}
}

func readFile(t *testing.T, p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func missing(t *testing.T, dir string) int {
	out := git(t, dir, "rev-list", "--objects", "--all", "--missing=print")
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "?") {
			n++
		}
	}
	return n
}

func TestPartialClone(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) { protocols(t, s, testPartialClone) })
}

func testPartialClone(t *testing.T, s store.Store, gitv func(dir string, args ...string) string) {
	{
		srv := newServer(t, s, repo.AcceptNonFastForward)
		remote := srv.url + "/r.git"
		src := testenv.GitRepo(t)
		commit(t, src, "one", map[string]string{"small.txt": "small", "dir/big.bin": strings.Repeat("x", 5000)})
		commit(t, src, "two", map[string]string{"dir/other.txt": "other"})
		git(t, src, "push", "-q", remote, "main")

		// Missing objects right after a --no-checkout clone. The history
		// holds 3 blobs (small.txt, big.bin, other.txt) and 4 trees (a
		// root and dir/ in each of 2 commits).
		for _, tc := range []struct {
			filter  string
			missing int
		}{
			{"blob:none", 3},     // every blob
			{"blob:limit=1k", 1}, // big.bin only
			{"tree:0", 2},        // both root trees (what is inside them is unknown)
		} {
			t.Run(tc.filter, func(t *testing.T) {
				dst := filepath.Join(t.TempDir(), "c")
				gitv("", "clone", "-q", "--no-checkout", "--filter="+tc.filter, remote, dst)
				if got := missing(t, dst); got != tc.missing {
					t.Fatalf("%s clone is missing %d objects, want %d", tc.filter, got, tc.missing)
				}
				// Checking out fetches what is missing, lazily.
				gitv(dst, "checkout", "-q", "main")
				if b := readFile(t, filepath.Join(dst, "dir", "big.bin")); len(b) != 5000 {
					t.Fatalf("big.bin after lazy fetch: %d bytes", len(b))
				}
				if b := readFile(t, filepath.Join(dst, "small.txt")); b != "small" {
					t.Fatalf("small.txt after lazy fetch: %q", b)
				}
			})
		}
	}
}

// git fetch follows annotated tags that point into what it fetches.
func TestTagFollowing(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		srv := newServer(t, s, repo.AcceptNonFastForward)
		remote := srv.url + "/r.git"
		src := testenv.GitRepo(t)
		commit(t, src, "one", map[string]string{"f": "1"})
		git(t, src, "push", "-q", remote, "main")

		for _, v := range []string{"2", "0"} {
			dst := filepath.Join(t.TempDir(), "c")
			git(t, "", "clone", "-q", remote, dst)
			commit(t, src, "next-"+v, map[string]string{"f": v})
			git(t, src, "tag", "-a", "t"+v, "-m", "tag "+v)
			git(t, src, "push", "-q", remote, "main", "t"+v)
			// No refspec: Git follows tags only when it fetches with the
			// remote's configured refspecs.
			git(t, dst, "-c", "protocol.version="+v, "fetch", "-q", "origin")
			if got := git(t, dst, "tag", "--list", "t"+v); got != "t"+v {
				t.Fatalf("protocol v%s: fetch did not follow tag t%s (tags: %q)", v, v, git(t, dst, "tag"))
			}
		}
	})
}
