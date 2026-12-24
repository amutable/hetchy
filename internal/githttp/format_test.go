package githttp_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

// A push creates a repository in the pusher's object format, whatever the
// server's default: Git's SHA-1 and SHA-256 repositories both push to a new
// repository, which then has that format, and clone back in it. A push in
// the other format to a repository that exists is refused by Git.
func TestPushCreatesInPushersFormat(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		for _, def := range []oid.Format{oid.SHA256, oid.SHA1} {
			srv := newServer(t, s, repo.AcceptNonFastForward)
			srv.repos.DefaultObjectFormat = def
			srcs := map[oid.Format]string{}
			for _, f := range []oid.Format{oid.SHA1, oid.SHA256} {
				name := "created-" + def.String() + "/" + f.String()
				remote := srv.url + "/" + name + ".git"
				src := testenv.GitRepoFormat(t, f.String())
				head := commit(t, src, "one", map[string]string{"a": "1"})
				git(t, src, "push", "-q", remote, "main")
				srcs[f] = src

				snap, err := srv.repos.Open(t.Context(), name)
				if err != nil {
					t.Fatal(err)
				}
				if snap.Format != f || snap.Manifest.ObjectFormat != f.String() {
					t.Fatalf("default %s: a %s push made a %s repository (manifest %q)", def, f, snap.Format, snap.Manifest.ObjectFormat)
				}
				dst := filepath.Join(t.TempDir(), "clone")
				git(t, "", "clone", "-q", remote, dst)
				if got := git(t, dst, "rev-parse", "--show-object-format"); got != f.String() {
					t.Fatalf("default %s: clone of a %s repository is %s", def, f, got)
				}
				if got := git(t, dst, "rev-parse", "HEAD"); got != head {
					t.Fatalf("default %s: clone's HEAD %s, want %s", def, got, head)
				}
				git(t, dst, "fsck", "--strict")
			}
			// Into an existing repository, only its own format.
			remote := srv.url + "/created-" + def.String() + "/sha256.git"
			out, err := testenv.TryGit(t, srcs[oid.SHA1], "push", remote, "main:other")
			if err == nil || !strings.Contains(out, "hash algorithm") {
				t.Fatalf("default %s: a SHA-1 push to a SHA-256 repository: %v\n%s", def, err, out)
			}
		}
	})
}
