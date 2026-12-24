package repo_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

func commitTo(t *testing.T, repos *repo.Repos, name string, f oid.Format, expect *oid.ID) (*repo.CommitResult, error) {
	t.Helper()
	return repos.Commit(context.Background(), name, repo.CommitRequest{
		Branch: "main", Message: "m", Author: repo.Signature{Name: "a", Email: "a@example.com"},
		Changes: []repo.Change{{Path: "f", Content: []byte(testenv.RandomID(t))}}, ObjectFormat: f, Expect: expect,
	})
}

// A repository is created in the deployment's default object format,
// SHA-256 unless set otherwise, and records it.
func TestDefaultObjectFormat(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		def, want oid.Format
	}{{0, oid.SHA256}, {oid.SHA256, oid.SHA256}, {oid.SHA1, oid.SHA1}} {
		repos := &repo.Repos{Store: memstore.New(), DefaultObjectFormat: c.def}
		snap, err := repos.Open(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		if snap.Format != c.want {
			t.Errorf("default %v: a new repository opens as %v, want %v", c.def, snap.Format, c.want)
		}
		res, err := commitTo(t, repos, "r", 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Commit.Format() != c.want {
			t.Errorf("default %v: commit %s is %v", c.def, res.Commit, res.Commit.Format())
		}
		snap, _ = repos.Open(ctx, "r")
		if snap.Manifest.ObjectFormat != c.want.String() || snap.Format != c.want {
			t.Errorf("default %v: manifest records %q, opens as %v", c.def, snap.Manifest.ObjectFormat, snap.Format)
		}
	}
}

// A commit may create a repository in either format, but not change an
// existing one's, nor name a head in the other format.
func TestObjectFormatFixedAtCreation(t *testing.T) {
	repos := &repo.Repos{Store: memstore.New()}
	first, err := commitTo(t, repos, "old", oid.SHA1, nil)
	if err != nil || first.Commit.Format() != oid.SHA1 {
		t.Fatalf("SHA-1 repository: %+v, %v", first, err)
	}
	var mismatch *repo.FormatMismatchError
	if _, err := commitTo(t, repos, "old", oid.SHA256, nil); !errors.As(err, &mismatch) || mismatch.Repo != oid.SHA1 {
		t.Fatalf("SHA-256 commit to a SHA-1 repository: %v", err)
	}
	// Naming the format it has, or none, is fine.
	if _, err := commitTo(t, repos, "old", oid.SHA1, &first.Commit); err != nil {
		t.Fatal(err)
	}
	// An expected head of the other format is refused for what it is, not
	// taken for a moved branch.
	other := oid.MustParseAny(strings.Repeat("a", 64))
	var inv *repo.InvalidError
	if _, err := commitTo(t, repos, "old", 0, &other); !errors.As(err, &inv) || !strings.Contains(err.Error(), "object format is sha1") {
		t.Fatalf("SHA-256 expected head in a SHA-1 repository: %v", err)
	}
}

// A manifest that records no object format is refused, not guessed at (a
// SHA-1 repository read as the SHA-256 default would misread every id).
func TestManifestWithoutFormatRefused(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	repos := &repo.Repos{Store: s}
	if _, err := commitTo(t, repos, "r", oid.SHA1, nil); err != nil {
		t.Fatal(err)
	}
	b, ver, err := store.ReadAll(ctx, s, manifest.Key("r"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	delete(m, "objectFormat")
	b, _ = json.Marshal(m)
	if _, err := s.Put(ctx, manifest.Key("r"), bytes.NewReader(b), store.Condition{IfMatch: ver.Version}); err != nil {
		t.Fatal(err)
	}

	if _, err := (&repo.Repos{Store: s}).Open(ctx, "r"); err == nil || !strings.Contains(err.Error(), "no object format") {
		t.Fatalf("a manifest without a format opened: %v", err)
	}
}

// Git's own SHA-256 and SHA-1 repositories push to a Hetchy repository of
// their format, and their clones are what was pushed.
func TestPushBothFormats(t *testing.T) {
	ctx := context.Background()
	for _, f := range []oid.Format{oid.SHA256, oid.SHA1} {
		t.Run(f.String(), func(t *testing.T) {
			src := testenv.GitRepoFormat(t, f.String())
			head := oid.MustParseAny(testenv.Commit(t, src, "one", map[string]string{"a": "1", "d/b": "2"}))
			if head.Format() != f {
				t.Fatalf("git made a %v commit", head.Format())
			}
			pack := packAll(t, src)
			repos := &repo.Repos{Store: memstore.New(), DefaultObjectFormat: f}
			res, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/main"}}, bytes.NewReader(pack), repo.PushOptions{})
			if err != nil || res[0].Err != "" {
				t.Fatalf("Push = %+v, %v", res, err)
			}
			snap, err := repos.Open(ctx, "r")
			if err != nil {
				t.Fatal(err)
			}
			entries, _, err := snap.List(head, "", true)
			if err != nil || len(entries) != 3 {
				t.Fatalf("listing: %v, %v", entries, err)
			}
			for _, e := range entries {
				if want := testenv.Git(t, src, "rev-parse", "HEAD:"+e.Path); e.ID.String() != want {
					t.Errorf("%s is %s, git says %s", e.Path, e.ID, want)
				}
			}
		})
	}
}

// packAll packs every object of a local repository.
func packAll(t *testing.T, dir string) []byte {
	t.Helper()
	cmd := exec.Command("sh", "-c", "git rev-list --objects --all | git pack-objects --stdout --delta-base-offset")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("pack-objects: %v", err)
	}
	return out
}
