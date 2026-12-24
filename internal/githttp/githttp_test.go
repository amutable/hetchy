package githttp_test

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/amutable/hetchy/internal/githttp"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

type server struct {
	url   string
	repos *repo.Repos
}

func newServer(t *testing.T, s store.Store, nonFF repo.NonFastForwardPolicy) *server {
	repos := &repo.Repos{Store: s, ChunkSize: 4096}
	srv := httptest.NewServer(&githttp.Handler{Repos: repos, NonFastForward: nonFF})
	t.Cleanup(srv.Close)
	return &server{url: srv.URL, repos: repos}
}

var git, commit = testenv.Git, testenv.Commit

func TestPushCloneFetch(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		srv := newServer(t, s, repo.AcceptNonFastForward)
		remote := srv.url + "/team/project.git"

		src := testenv.GitRepo(t)
		commit(t, src, "first", map[string]string{"README": "hello\n", "dir/a.txt": "a\n"})
		c2 := commit(t, src, "second", map[string]string{"dir/b.txt": "b\n"})
		git(t, src, "tag", "-a", "v1", "-m", "version 1")
		git(t, src, "branch", "feature")
		git(t, src, "push", "-q", remote, "main", "feature", "v1")

		// Clone with each protocol version.
		for _, v := range []string{"2", "1", "0"} {
			dst := filepath.Join(t.TempDir(), "clone")
			git(t, "", "-c", "protocol.version="+v, "clone", "-q", remote, dst)
			if got := git(t, dst, "rev-parse", "HEAD"); got != c2 {
				t.Fatalf("protocol v%s: HEAD = %s, want %s", v, got, c2)
			}
			if got := git(t, dst, "rev-parse", "v1^{commit}"); got != c2 {
				t.Fatalf("protocol v%s: v1 = %s, want %s", v, got, c2)
			}
			if got := git(t, dst, "branch", "-r"); !strings.Contains(got, "origin/feature") {
				t.Fatalf("protocol v%s: remote branches %q lack feature", v, got)
			}
			git(t, dst, "fsck", "--strict")
		}

		// Incremental fetch, in each protocol version.
		dst := filepath.Join(t.TempDir(), "clone")
		git(t, "", "clone", "-q", remote, dst)
		c3 := commit(t, src, "third", map[string]string{"dir/a.txt": "a2\n"})
		git(t, src, "push", "-q", remote, "main")
		for _, v := range []string{"2", "0"} {
			git(t, dst, "-c", "protocol.version="+v, "fetch", "-q", "origin")
			if got := git(t, dst, "rev-parse", "origin/main"); got != c3 {
				t.Fatalf("protocol v%s fetch: origin/main = %s, want %s", v, got, c3)
			}
		}
		git(t, dst, "merge", "-q", "--ff-only", "origin/main")
		git(t, dst, "fsck", "--strict")

		// A push from the clone, then the original pulls it.
		c4 := commit(t, dst, "fourth", map[string]string{"new.txt": "new\n"})
		git(t, dst, "push", "-q", "origin", "main")
		git(t, src, "pull", "-q", "--ff-only", remote, "main")
		if got := git(t, src, "rev-parse", "HEAD"); got != c4 {
			t.Fatalf("after pull: HEAD = %s, want %s", got, c4)
		}
	})
}

// TestPushProgress checks that a push hears how the server's work on its
// pack goes, as Git's own server tells it, and that a quiet push does not.
func TestPushProgress(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		srv := newServer(t, s, repo.AcceptNonFastForward)
		src := testenv.GitRepo(t)
		// Versions of one file, so the pack holds deltas to resolve.
		body := strings.Repeat("a line that stays the same in every version\n", 100)
		for i := range 5 {
			commit(t, src, "version", map[string]string{"f.txt": body + strings.Repeat("x", i) + "\n"})
		}
		out, err := testenv.TryGit(t, src, "push", "--progress", srv.url+"/team/loud.git", "main")
		if err != nil {
			t.Fatalf("push: %v\n%s", err, out)
		}
		for _, want := range []string{"remote: Resolving deltas: 100% (", "remote: Writing index: 100% (", "done."} {
			if !strings.Contains(out, want) {
				t.Errorf("push output lacks %q:\n%s", want, out)
			}
		}
		out, err = testenv.TryGit(t, src, "push", "-q", srv.url+"/team/quiet.git", "main")
		if err != nil {
			t.Fatalf("quiet push: %v\n%s", err, out)
		}
		if strings.Contains(out, "remote:") {
			t.Errorf("a quiet push heard from the server:\n%s", out)
		}
	})
}

// TestCloneProgress checks that a clone of a repository of several packs
// hears the server count its objects, in both protocols, and that a clone
// asking for no progress hears nothing.
func TestCloneProgress(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		srv := newServer(t, s, repo.AcceptNonFastForward)
		remote := srv.url + "/team/r.git"
		src := testenv.GitRepo(t)
		commit(t, src, "first", map[string]string{"a.txt": "a\n"})
		git(t, src, "push", "-q", remote, "main")
		commit(t, src, "second", map[string]string{"b.txt": "b\n"})
		git(t, src, "push", "-q", remote, "main") // a second pack
		for _, v := range []string{"2", "0"} {
			out, err := testenv.TryGit(t, "", "-c", "protocol.version="+v, "clone", "--progress", remote, filepath.Join(t.TempDir(), "c"))
			if err != nil {
				t.Fatalf("v%s clone: %v\n%s", v, err, out)
			}
			if !strings.Contains(out, "remote: Counting objects: 100% (") || !strings.Contains(out, "done.") {
				t.Errorf("v%s clone output lacks the server's counting:\n%s", v, out)
			}
			out, err = testenv.TryGit(t, "", "-c", "protocol.version="+v, "clone", "--no-progress", remote, filepath.Join(t.TempDir(), "q"))
			if err != nil {
				t.Fatalf("v%s quiet clone: %v\n%s", v, err, out)
			}
			if strings.Contains(out, "remote:") {
				t.Errorf("v%s clone with --no-progress heard from the server:\n%s", v, out)
			}
		}
	})
}

func TestMissingRepository(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		srv := newServer(t, s, repo.AcceptNonFastForward)
		if out, err := testenv.TryGit(t, "", "clone", "-q", srv.url+"/nope.git", filepath.Join(t.TempDir(), "x")); err == nil {
			t.Fatalf("cloning a missing repository succeeded: %s", out)
		}
		for _, bad := range []string{"/../x.git", "/.hidden.git", "/a//b.git"} {
			if out, err := testenv.TryGit(t, "", "ls-remote", srv.url+bad); err == nil {
				t.Errorf("ls-remote %s succeeded: %s", bad, out)
			}
		}
	})
}

func TestForcePush(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		for name, policy := range map[string]repo.NonFastForwardPolicy{
			"accept": repo.AcceptNonFastForward, "confirm": repo.ConfirmNonFastForward, "refuse": repo.RefuseNonFastForward,
		} {
			t.Run(name, func(t *testing.T) {
				testForcePush(t, testenv.Prefixed(s, name+"/"), policy)
			})
		}
	})
}

func testForcePush(t *testing.T, s store.Store, policy repo.NonFastForwardPolicy) {
	srv := newServer(t, s, policy)
	remote := srv.url + "/r.git"
	src := testenv.GitRepo(t)
	commit(t, src, "one", map[string]string{"f": "1"})
	c2 := commit(t, src, "two", map[string]string{"f": "2"})
	git(t, src, "push", "-q", remote, "main")
	git(t, src, "reset", "-q", "--hard", "HEAD~1")
	c3 := commit(t, src, "rewritten", map[string]string{"f": "3"})
	main := func() string { return git(t, src, "ls-remote", remote, "refs/heads/main") }
	out, err := testenv.TryGit(t, src, "push", "-f", remote, "main")
	switch policy {
	case repo.RefuseNonFastForward:
		if err == nil || !strings.Contains(out, "non-fast-forward") ||
			!strings.Contains(out, "remote: hetchy: refs/heads/main: this server refuses pushes that rewrite a branch") {
			t.Fatalf("force push was not refused with why: %v\n%s", err, out)
		}
		if !strings.HasPrefix(main(), c2) {
			t.Fatalf("main = %s, want %s", main(), c2)
		}
		return
	case repo.ConfirmNonFastForward:
		// Refused, saying what it would do and how to confirm it.
		if err == nil || !strings.Contains(out, "remote: hetchy: refs/heads/main: this push rewrites the branch from "+c2[:12]+" to "+c3[:12]) ||
			!strings.Contains(out, "taking 1 commit off it, so it was not applied") ||
			!strings.Contains(out, "push the same again within a minute") {
			t.Fatalf("force push was not refused pending confirmation: %v\n%s", err, out)
		}
		if !strings.HasPrefix(main(), c2) {
			t.Fatalf("main = %s after a refused force push, want %s", main(), c2)
		}
		// The same again: applied.
		out = git(t, src, "push", "-f", remote, "main")
		if !strings.Contains(out, "remote: hetchy: refs/heads/main: force push confirmed") {
			t.Fatalf("confirming push did not say so:\n%s", out)
		}
		if !strings.HasPrefix(main(), c3) {
			t.Fatalf("main = %s after confirming, want %s", main(), c3)
		}
		// Another rewrite needs confirming afresh, with --force-with-lease
		// as with --force.
		git(t, src, "reset", "-q", "--hard", "HEAD~1")
		c4 := commit(t, src, "rewritten again", map[string]string{"f": "4"})
		lease := "--force-with-lease=main:" + c3
		if out, err := testenv.TryGit(t, src, "push", lease, remote, "main"); err == nil {
			t.Fatalf("a second rewrite was applied unconfirmed:\n%s", out)
		}
		git(t, src, "push", lease, remote, "main")
		if !strings.HasPrefix(main(), c4) {
			t.Fatalf("main = %s after confirming with a lease, want %s", main(), c4)
		}
	default:
		if err != nil {
			t.Fatalf("force push: %v\n%s", err, out)
		}
		if !strings.HasPrefix(main(), c3) {
			t.Fatalf("main = %s, want %s", main(), c3)
		}
		// Accepted, but the pusher is told it was a force push.
		if !strings.Contains(out, "remote: hetchy: warning: refs/heads/main: the branch was rewritten from "+c2[:12]+" to "+c3[:12]) ||
			!strings.Contains(out, "and 1 commit came off it") {
			t.Fatalf("no non-fast-forward notice in push output:\n%s", out)
		}
	}
	// A fast-forward push carries no notice.
	commit(t, src, "next", map[string]string{"f": "next"})
	if out := git(t, src, "push", remote, "main"); strings.Contains(out, "rewr") || strings.Contains(out, "force") {
		t.Fatalf("fast-forward push got a notice:\n%s", out)
	}
}

func TestDelete(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) { testDelete(t, s) })
}

func testDelete(t *testing.T, s store.Store) {
	srv := newServer(t, s, repo.AcceptNonFastForward)
	remote := srv.url + "/r.git"
	src := testenv.GitRepo(t)
	commit(t, src, "one", map[string]string{"f": "1"})
	git(t, src, "branch", "a")
	git(t, src, "branch", "b")
	git(t, src, "push", "-q", remote, "main", "a", "b")

	git(t, src, "push", "-q", remote, ":a")
	if got := git(t, src, "ls-remote", remote, "refs/heads/a"); got != "" {
		t.Fatalf("deleted branch still listed: %q", got)
	}
	if got := git(t, src, "ls-remote", remote, "refs/heads/b"); got == "" {
		t.Fatal("deleting a also removed b")
	}
}

// Of concurrent pushes to the same branch, one wins and the rest are
// rejected, and the branch ends at the winner.
func TestConcurrentPushes(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		srv := newServer(t, s, repo.AcceptNonFastForward)
		remote := srv.url + "/r.git"
		base := testenv.GitRepo(t)
		commit(t, base, "base", map[string]string{"f": "0"})
		git(t, base, "push", "-q", remote, "main")

		const n = 4
		heads := make([]string, n)
		dirs := make([]string, n)
		for i := range n {
			dirs[i] = filepath.Join(t.TempDir(), "c")
			git(t, "", "clone", "-q", remote, dirs[i])
			heads[i] = commit(t, dirs[i], "change", map[string]string{"f": string(rune('a' + i))})
		}
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = testenv.TryGit(t, dirs[i], "push", "-q", "origin", "main")
			}()
		}
		wg.Wait()
		won := -1
		for i, err := range errs {
			if err == nil {
				if won >= 0 {
					t.Fatalf("pushes %d and %d both succeeded", won, i)
				}
				won = i
			}
		}
		if won < 0 {
			t.Fatal("no push succeeded")
		}
		if got := git(t, base, "ls-remote", remote, "refs/heads/main"); !strings.HasPrefix(got, heads[won]) {
			t.Fatalf("main = %s, want the winner %s", got, heads[won])
		}
	})
}
