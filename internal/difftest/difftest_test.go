// Package difftest runs the same Git operations against Git's own server
// (git http-backend) and Hetchy, and compares what a user would observe:
// refs, push results, the objects a clone ends up with, shallow boundaries,
// and fsck. A difference is a Hetchy bug or a deliberate deviation, listed in
// deviations below with its reason.
package difftest

import (
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/githttp"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// objectFormat is the object format the scenarios run in: of the bare
// repositories git http-backend serves, of the repositories Hetchy creates,
// and of the local repositories pushed from. TestDifferential runs every
// scenario in each.
var objectFormat = "sha256"

// server is a Git HTTP server under test.
type server struct {
	name string
	url  string
	// create makes an empty repository (git http-backend cannot create one
	// on push; Hetchy creates it on the first push and needs nothing).
	create func(t *testing.T, repo string)
}

// reference serves bare repositories with git http-backend over CGI,
// configured to allow what Hetchy allows: push, filters, and fetching any
// object a partial clone asks for.
func reference(t *testing.T) *server {
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git is not installed")
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("git-http-backend is not installed")
	}
	root := t.TempDir()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env := []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1",
			"HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		// What a web server's configuration would pass on for protocol v2.
		if p := r.Header.Get("Git-Protocol"); p != "" {
			env = append(env, "GIT_PROTOCOL="+p)
		}
		(&cgi.Handler{Path: backend, Env: env}).ServeHTTP(w, r)
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &server{name: "git http-backend", url: srv.URL, create: func(t *testing.T, name string) {
		dir := filepath.Join(root, name+".git")
		testenv.Git(t, "", "init", "-q", "--bare", "--object-format="+objectFormat, "-b", "main", dir)
		for _, kv := range [][2]string{
			{"http.receivepack", "true"},
			{"uploadpack.allowFilter", "true"},
			{"uploadpack.allowAnySHA1InWant", "true"},
		} {
			testenv.Git(t, dir, "config", kv[0], kv[1])
		}
	}}
}

func hetchy(t *testing.T) *server {
	// Small chunks, and a cache that keeps nothing, so packs span several
	// chunks and every read is a ranged read from the store.
	f, err := oid.ParseFormat(objectFormat)
	if err != nil {
		t.Fatal(err)
	}
	repos := &repo.Repos{Store: memstore.New(), ChunkSize: 1000, CacheMaxBytes: 1, DefaultObjectFormat: f}
	srv := httptest.NewServer(&githttp.Handler{Repos: repos})
	t.Cleanup(srv.Close)
	return &server{name: "hetchy", url: srv.URL, create: func(*testing.T, string) {}}
}

// transcript records observations, one per line.
type transcript struct {
	t     *testing.T
	lines []string
}

func (tr *transcript) note(step, what string) {
	tr.lines = append(tr.lines, step+": "+what)
}

// run runs git and records its exit status and what it told the user.
func (tr *transcript) run(step, dir string, args ...string) string {
	tr.t.Helper()
	out, err := testenv.TryGit(tr.t, dir, args...)
	status := "ok"
	if err != nil {
		status = "failed"
	}
	tr.note(step, "exit "+status)
	tr.messages(step, out)
	return out
}

var (
	// progress is git's and the server's progress chatter, not a message.
	progress = regexp.MustCompile(`^(remote: )?(Counting|Compressing|Enumerating|Writing|Resolving|Receiving|Total|Unpacking|Delta compression|Updating|From|To) |^(remote: )?$|^ \* |^ [-+*! =]|^\s+[0-9a-f]{7,}\.\.`)
	objectID = regexp.MustCompile(`\b(?:[0-9a-f]{64}|[0-9a-f]{40})\b`)
	shortID  = regexp.MustCompile(`\b[0-9a-f]{7,12}\b`)
)

// messages records what git told the user, beyond progress: errors,
// warnings, hints and the server's own remote: lines, with the server's
// URL, object ids and local paths made the same for both servers.
func (tr *transcript) messages(step, out string) {
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimRight(l, " \r")
		if progress.MatchString(l) || strings.HasPrefix(l, "Cloning into") {
			continue
		}
		tr.note(step, "says "+tr.normalize(l))
	}
}

func (tr *transcript) normalize(l string) string {
	l = urlPattern.ReplaceAllString(l, "<server>")
	l = objectID.ReplaceAllString(l, "<id>")
	l = shortID.ReplaceAllString(l, "<id>")
	l = tmpPattern.ReplaceAllString(l, "<dir>")
	return l
}

var (
	urlPattern = regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+`)
	tmpPattern = regexp.MustCompile(`/tmp/[^ '"]+`)
)

// refs records the remote's refs as ls-remote lists them.
func (tr *transcript) refs(step, remote string) {
	tr.t.Helper()
	out, err := testenv.TryGit(tr.t, "", "ls-remote", remote)
	if err != nil {
		tr.note(step, "ls-remote failed")
		return
	}
	lines := strings.Split(out, "\n")
	sort.Strings(lines)
	tr.note(step, "refs\n    "+strings.Join(lines, "\n    "))
}

// push records each ref's outcome as `git push --porcelain` reports it: the
// flag (* new, space fast-forward, + forced, - deleted, ! rejected, = up
// to date), the ref, and the summary with any reason the client or the
// server gave; then the rest of what git said.
func (tr *transcript) push(step, dir string, args ...string) {
	tr.t.Helper()
	out, err := testenv.TryGit(tr.t, dir, append([]string{"push", "--porcelain"}, args...)...)
	var results, rest []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, "\t")
		if len(f) >= 3 && len(f[0]) == 1 {
			results = append(results, f[0]+" "+tr.normalize(f[1])+" "+tr.normalize(f[2]))
			continue
		}
		if l != "Done" {
			rest = append(rest, l)
		}
	}
	sort.Strings(results)
	status := "ok"
	if err != nil {
		status = "failed"
	}
	tr.note(step, "push exit "+status+" ["+strings.Join(results, ", ")+"]")
	tr.messages(step, strings.Join(rest, "\n"))
}

// repoState records what a local repository holds: its reachable objects
// (missing ones marked by rev-list's "?"), its shallow boundary, the commit
// count of HEAD, and fsck.
func (tr *transcript) repoState(step, dir string) {
	tr.t.Helper()
	objs := testenv.Git(tr.t, dir, "rev-list", "--objects", "--all", "--missing=print")
	lines := strings.Split(objs, "\n")
	for i, l := range lines {
		lines[i], _, _ = strings.Cut(l, " ") // object ids only
	}
	sort.Strings(lines)
	shallow := ""
	if b, err := os.ReadFile(filepath.Join(dir, ".git", "shallow")); err == nil {
		s := strings.Fields(string(b))
		sort.Strings(s)
		shallow = strings.Join(s, ",")
	}
	count, _ := testenv.TryGit(tr.t, dir, "rev-list", "--count", "HEAD")
	_, fsckErr := testenv.TryGit(tr.t, dir, "fsck", "--connectivity-only")
	tr.note(step, fmt.Sprintf("objects %d [%s] shallow [%s] HEAD commits %s fsck %v",
		len(lines), strings.Join(lines, " "), shallow, count, fsckErr == nil))
}

// scenario is a sequence of Git operations against one server.
type scenario func(t *testing.T, tr *transcript, s *server)

// deviations lists scenarios where Hetchy deliberately differs, and why.
// Each is also described in docs/ARCHITECTURE.md ("Differences from Git's
// server").
var deviations = map[string]string{
	"empty repository": "a repository exists from its first push or API commit; " +
		"before that Hetchy answers 404, where git http-backend serves the empty repository git init made",
	"first push without main": "Hetchy points HEAD at the first branch pushed (as GitHub does); " +
		"git http-backend keeps the HEAD git init set, here a main that was never pushed",
}

func compare(t *testing.T, name string, sc scenario) {
	t.Run(name, func(t *testing.T) {
		var got [2][]string
		for i, s := range []*server{reference(t), hetchy(t)} {
			tr := &transcript{t: t}
			sc(t, tr, s)
			got[i] = tr.lines
		}
		ref, het := got[0], got[1]
		t.Logf("git http-backend transcript:\n%s", strings.Join(ref, "\n"))
		var diffs []string
		for _, d := range diff(ref, het) {
			if why, ok := allowedMessages(name, d); ok {
				t.Logf("known difference in what git says (%s):\n%s", why, d)
				continue
			}
			diffs = append(diffs, d)
		}
		if len(diffs) > 0 {
			if why, ok := deviations[name]; ok {
				t.Skipf("known deviation: %s", why)
			}
			t.Fatalf("differs from git http-backend (- git http-backend, + hetchy):\n%s", strings.Join(diffs, "\n"))
		}
	})
}

// diff returns the hunks in which b differs from a, each as its "-" lines
// then its "+" lines.
func diff(a, b []string) []string {
	// Longest common subsequence, by dynamic programming: transcripts are
	// short.
	l := make([][]int, len(a)+1)
	for i := range l {
		l[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				l[i][j] = l[i+1][j+1] + 1
			} else {
				l[i][j] = max(l[i+1][j], l[i][j+1])
			}
		}
	}
	var hunks []string
	var del, add []string
	flush := func() {
		if len(del)+len(add) > 0 {
			hunks = append(hunks, strings.Join(append(del, add...), "\n"))
			del, add = nil, nil
		}
	}
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			flush()
			i, j = i+1, j+1
		case j < len(b) && (i == len(a) || l[i][j+1] >= l[i+1][j]):
			add = append(add, "+ "+b[j])
			j++
		default:
			del = append(del, "- "+a[i])
			i++
		}
	}
	flush()
	return hunks
}

// messageDeviation is a deliberate difference in what git tells the user:
// Hetchy says more, or says it more clearly. Lines are the transcript's,
// "-" for git http-backend's and "+" for Hetchy's; a differing hunk is
// allowed only if every one of its lines is listed, so any other change to
// these messages still fails. Each is also in docs/ARCHITECTURE.md
// ("Differences from Git's server").
type messageDeviation struct {
	why   string
	lines []string
}

var messageDeviations = map[string][]messageDeviation{
	"rejected and forced pushes": {{
		// The harness runs Hetchy accepting force pushes, as git
		// http-backend does; confirming them is TestForcePush's.
		why: "Hetchy tells the pusher that a forced update removed commits from the branch, and how many",
		lines: []string{
			"+ forced: says remote: hetchy: warning: refs/heads/main: the branch was rewritten from <id> to <id>,",
			"+ forced: says remote: hetchy: warning: and 1 commit came off it. This server accepts such pushes;",
			"+ forced: says remote: hetchy: warning: its operator can require them to be confirmed, or refuse them.",
		},
	}},
	"non-commits on branches": {{
		why: "Hetchy gives the reason in the ref's own status line, where git shows 'failed to update ref' " +
			"and the reason on a separate remote: line",
		lines: []string{
			"- tree on a branch: push exit failed [! <id>:refs/heads/tree [remote rejected] (failed to update ref)]",
			"- tree on a branch: says remote: error: cannot update ref 'refs/heads/tree': trying to write non-commit object <id> to branch 'refs/heads/tree'",
			"+ tree on a branch: push exit failed [! <id>:refs/heads/tree [remote rejected] (branch must point to a commit)]",
			"- blob on a branch: push exit failed [! <id>:refs/heads/blob [remote rejected] (failed to update ref)]",
			"- blob on a branch: says remote: error: cannot update ref 'refs/heads/blob': trying to write non-commit object <id> to branch 'refs/heads/blob'",
			"+ blob on a branch: push exit failed [! <id>:refs/heads/blob [remote rejected] (branch must point to a commit)]",
		},
	}, {
		why: "as above, against newer Git (as on CI's runners), which words its status and reason differently",
		lines: []string{
			"- tree on a branch: push exit failed [! <id>:refs/heads/tree [remote rejected] (invalid new value provided)]",
			"- tree on a branch: says remote: error: trying to write non-commit object <id> to branch 'refs/heads/tree'",
			"+ tree on a branch: push exit failed [! <id>:refs/heads/tree [remote rejected] (branch must point to a commit)]",
			"- blob on a branch: push exit failed [! <id>:refs/heads/blob [remote rejected] (invalid new value provided)]",
			"- blob on a branch: says remote: error: trying to write non-commit object <id> to branch 'refs/heads/blob'",
			"+ blob on a branch: push exit failed [! <id>:refs/heads/blob [remote rejected] (branch must point to a commit)]",
		},
	}},
	"missing objects": {{
		why: "a repository is created by its first push, with no git init, so Hetchy says so",
		lines: []string{
			`+ clone missing repo: says remote: hetchy: repository "nope" does not exist; pushing to it creates it`,
		},
	}},
}

// allowedMessages reports whether every line of a differing hunk is listed
// as a deliberate difference for the scenario, and why.
func allowedMessages(scenario, hunk string) (string, bool) {
	for _, d := range messageDeviations[scenario] {
		all := true
		for _, l := range strings.Split(hunk, "\n") {
			if !slices.Contains(d.lines, l) {
				all = false
				break
			}
		}
		if all {
			return d.why, true
		}
	}
	return "", false
}

var day = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// history makes a local repository with n commits on main, a day apart,
// an annotated tag v1 on the second, and a branch side off the first.
func history(t *testing.T, n int) string {
	src := testenv.GitRepoFormat(t, objectFormat)
	for i := range n {
		testenv.CommitAt(t, src, fmt.Sprintf("c%d", i), day.Add(time.Duration(i)*24*time.Hour),
			map[string]string{fmt.Sprintf("dir/f%d.txt", i): strings.Repeat(fmt.Sprint(i), 50*(i+1))})
		if i == 1 {
			testenv.Git(t, src, "tag", "-a", "v1", "-m", "v1")
		}
	}
	testenv.Git(t, src, "branch", "side", "HEAD~"+fmt.Sprint(n-1))
	return src
}

// clone clones and records what git said; it returns the clone's
// directory, or "" if the clone failed.
func (tr *transcript) clone(args ...string) string {
	tr.t.Helper()
	dst := filepath.Join(tr.t.TempDir(), "clone")
	out, err := testenv.TryGit(tr.t, "", append(append([]string{"clone", "-q"}, args...), dst)...)
	tr.messages("clone", out)
	if err != nil {
		return ""
	}
	return dst
}

// TestDifferential runs every scenario in both object formats.
func TestDifferential(t *testing.T) {
	for _, f := range []string{"sha256", "sha1"} {
		t.Run(f, func(t *testing.T) {
			objectFormat = f
			differential(t)
		})
	}
}

func differential(t *testing.T) {
	compare(t, "push and clone", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 4)
		tr.push("first push", src, remote, "main", "side", "v1")
		tr.refs("after push", remote)
		for _, v := range []string{"2", "0"} {
			dst := tr.clone("-c", "protocol.version="+v, remote)
			tr.note("clone v"+v, fmt.Sprint(dst != ""))
			if dst != "" {
				tr.repoState("clone v"+v, dst)
			}
		}
	})

	compare(t, "fetch and pull", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 3)
		tr.push("push", src, remote, "main")
		dst := tr.clone(remote)
		testenv.CommitAt(t, src, "c3", day.Add(10*24*time.Hour), map[string]string{"new.txt": "new"})
		testenv.Git(t, src, "tag", "-a", "v2", "-m", "v2")
		tr.push("push more", src, remote, "main", "v2")
		for _, v := range []string{"2", "0"} {
			tr.run("fetch v"+v, dst, "-c", "protocol.version="+v, "fetch", "-q", "origin")
		}
		tr.note("tags followed", testenv.Git(t, dst, "tag", "--list"))
		tr.run("pull", dst, "pull", "-q", "--ff-only")
		tr.repoState("after pull", dst)
	})

	compare(t, "rejected and forced pushes", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 3)
		tr.push("push", src, remote, "main", "side")
		testenv.Git(t, src, "reset", "-q", "--hard", "HEAD~1")
		testenv.CommitAt(t, src, "rewrite", day.Add(20*24*time.Hour), map[string]string{"x": "1"})
		tr.push("non-fast-forward", src, remote, "main")
		stale := strings.Repeat("1", map[string]int{"sha1": 40, "sha256": 64}[objectFormat])
		tr.push("stale lease", src, remote, "--force-with-lease=main:"+stale, "main")
		tr.push("forced", src, remote, "--force", "main")
		tr.push("delete side", src, remote, ":side")
		tr.push("delete missing", src, remote, ":nope")
		tr.push("up to date", src, remote, "main")
		tr.refs("end", remote)
	})

	compare(t, "atomic push", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 3)
		tr.push("push", src, remote, "main", "side")
		testenv.CommitAt(t, src, "more", day.Add(30*24*time.Hour), map[string]string{"y": "1"})
		testenv.Git(t, src, "branch", "-f", "side", "HEAD~2")
		// main fast-forwards; side would be non-fast-forward.
		tr.push("atomic, one rejected", src, remote, "--atomic", "main", "side")
		tr.refs("end", remote)
	})

	// Each clone below sets protocol.version in the new repository, so the
	// fetches that follow in it speak the same version.
	for _, v := range []string{"2", "0"} {
		proto := []string{"-c", "protocol.version=" + v}
		clone := func(tr *transcript, args ...string) string {
			return tr.clone(append(proto, args...)...)
		}

		compare(t, "shallow v"+v, func(t *testing.T, tr *transcript, s *server) {
			s.create(t, "r")
			remote := s.url + "/r.git"
			src := history(t, 5)
			tr.push("push", src, remote, "main", "side", "v1")
			dst := clone(tr, "--depth=1", remote)
			tr.repoState("depth 1", dst)
			tr.run("deepen 2", dst, "fetch", "-q", "--deepen=2")
			tr.repoState("deepened", dst)
			tr.run("unshallow", dst, "fetch", "-q", "--unshallow")
			tr.repoState("unshallowed", dst)
			since := clone(tr, "--shallow-since=2026-01-03T00:00:00Z", remote)
			tr.repoState("since", since)
			excl := clone(tr, "--shallow-exclude=v1", remote)
			tr.repoState("exclude", excl)
			two := clone(tr, "--depth=2", "--no-single-branch", remote)
			tr.repoState("depth 2, all branches", two)
		})

		compare(t, "partial clone v"+v, func(t *testing.T, tr *transcript, s *server) {
			s.create(t, "r")
			remote := s.url + "/r.git"
			src := history(t, 3)
			testenv.CommitAt(t, src, "big", day.Add(40*24*time.Hour),
				map[string]string{"big.bin": strings.Repeat("x", 5000)})
			tr.push("push", src, remote, "main")
			for _, f := range []string{"blob:none", "blob:limit=1k", "tree:0"} {
				dst := clone(tr, "--no-checkout", "--filter="+f, remote)
				tr.repoState("filter "+f, dst)
				tr.run("checkout "+f, dst, "checkout", "-q", "main")
				tr.repoState("checked out "+f, dst)
			}
		})
	}

	compare(t, "empty repository", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		tr.refs("before any push", remote)
		dst := tr.clone(remote)
		tr.note("clone of empty", fmt.Sprint(dst != ""))
	})

	compare(t, "first push without main", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 2)
		testenv.Git(t, src, "branch", "-m", "main", "trunk")
		tr.push("push trunk", src, remote, "trunk")
		tr.refs("refs", remote)
		dst := tr.clone(remote)
		if dst != "" {
			out, _ := testenv.TryGit(t, dst, "symbolic-ref", "-q", "HEAD")
			tr.note("clone checks out", out)
		}
	})

	compare(t, "tags", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 3)
		testenv.Git(t, src, "tag", "light", "HEAD~1")
		testenv.Git(t, src, "tag", "-a", "treetag", "-m", "a tree", "HEAD^{tree}")
		testenv.Git(t, src, "tag", "-a", "nested", "-m", "tag of a tag", "v1")
		tr.push("push tags", src, remote, "main", "--tags")
		tr.refs("refs", remote)
		testenv.Git(t, src, "tag", "-f", "light", "HEAD")
		tr.push("move tag without force", src, remote, "refs/tags/light")
		tr.push("move tag with force", src, remote, "--force", "refs/tags/light")
		dst := tr.clone(remote)
		tr.repoState("clone", dst)
	})

	compare(t, "many refs", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 3)
		for i := range 150 {
			testenv.Git(t, src, "branch", fmt.Sprintf("b/%03d", i), fmt.Sprintf("HEAD~%d", i%3))
		}
		tr.push("push all", src, remote, "--all")
		tr.refs("refs", remote)
		tr.push("delete half", src, remote, "--delete", "b/000", "b/001", "b/002", "b/149")
		tr.refs("after delete", remote)
	})

	compare(t, "non-commits on branches", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 2)
		tr.push("push", src, remote, "main")
		tree := testenv.Git(t, src, "rev-parse", "HEAD^{tree}")
		blob := testenv.Git(t, src, "rev-parse", "HEAD:dir/f0.txt")
		tr.push("tree on a branch", src, remote, tree+":refs/heads/tree")
		tr.push("blob on a branch", src, remote, blob+":refs/heads/blob")
		tr.push("blob as a tag", src, remote, blob+":refs/tags/blobtag")
		tr.refs("refs", remote)
	})

	compare(t, "missing objects", func(t *testing.T, tr *transcript, s *server) {
		s.create(t, "r")
		remote := s.url + "/r.git"
		src := history(t, 2)
		tr.push("push", src, remote, "main")
		// Fetching a commit the server does not have.
		dst := tr.clone(remote)
		tr.run("fetch unknown", dst, "fetch", "-q", "origin", strings.Repeat("ab", 20))
		tr.run("clone missing repo", "", "clone", "-q", s.url+"/nope.git", filepath.Join(t.TempDir(), "x"))
	})
}
