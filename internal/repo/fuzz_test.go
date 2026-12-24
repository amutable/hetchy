package repo

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// FuzzResolve parses arbitrary commit-ish against a small history: Resolve
// must not panic, and whatever it accepts must be a commit of the
// repository.
func FuzzResolve(f *testing.F) {
	ctx := context.Background()
	repos := &Repos{Store: memstore.New()}
	var commits []oid.ID
	for i := range 4 {
		res, err := repos.Commit(ctx, "r", CommitRequest{
			Branch: "main", Message: "m", Author: Signature{Name: "a", Email: "a@example.com"},
			Changes: []Change{{Path: fmt.Sprintf("f%d", i), Content: []byte{byte(i)}}},
		})
		if err != nil {
			f.Fatal(err)
		}
		commits = append(commits, res.Commit)
	}
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		f.Fatal(err)
	}
	head := commits[len(commits)-1].String()
	for _, s := range []string{"HEAD", "main", "refs/heads/main", "main~1", "HEAD^", "HEAD^^",
		"main~3", "main~4", "HEAD^2", "main^0", head, head[:7], head[:4], "HEAD~99999999999999999999",
		"main~1^1~1", "^", "~", "HEAD~", "refs/heads/", "../main"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, rev string) {
		h, err := snap.Resolve(rev)
		if err != nil {
			return
		}
		if _, err := snap.commit(h); err != nil {
			t.Fatalf("Resolve(%q) = %s, not a commit: %v", rev, h, err)
		}
	})
}

func FuzzCleanPath(f *testing.F) {
	for _, s := range []string{"a/b", "/a/", "../x", "a/./b", ".git/config", "a//b", "a\\b", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		c, err := CleanPath(p)
		if err != nil {
			return
		}
		if c == "" {
			return
		}
		if strings.HasPrefix(c, "/") || strings.HasSuffix(c, "/") || strings.Contains(c, "//") {
			t.Fatalf("CleanPath(%q) = %q", p, c)
		}
		for _, seg := range strings.Split(c, "/") {
			if seg == "." || seg == ".." || strings.EqualFold(seg, ".git") || strings.ContainsRune(seg, 0) {
				t.Fatalf("CleanPath(%q) = %q keeps segment %q", p, c, seg)
			}
		}
		if again, err := CleanPath(c); err != nil || again != c {
			t.Fatalf("CleanPath is not idempotent on %q: %q, %v", c, again, err)
		}
	})
}

func FuzzValidRefName(f *testing.F) {
	for _, s := range []string{"refs/heads/main", "refs/heads/a..b", "refs/heads/x.lock", "refs/tags/v1", "HEAD"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if !validRefName(s) {
			return
		}
		if !strings.HasPrefix(s, "refs/") || strings.Contains(s, "..") || strings.Contains(s, "//") {
			t.Fatalf("validRefName(%q) accepted", s)
		}
	})
}
