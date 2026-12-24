package githttp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/githttp"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// An instance with no memory free for a request refuses it before reading
// it, and Git shows the user why, for a clone and a push alike; once
// memory is free again, the same clone succeeds.
func TestBusyRefused(t *testing.T) {
	// A push reserves room for its largest object, capped at all there is:
	// with objects this large allowed, one push fills the instance.
	repos := &repo.Repos{Store: memstore.New(), ChunkSize: 4096, MemoryBytes: 64 << 20, MaxObjectBytes: 1 << 40,
		AdmitWait: time.Second}
	srv := httptest.NewServer(&githttp.Handler{Repos: repos})
	t.Cleanup(srv.Close)
	remote := srv.URL + "/r.git"
	src := testenv.GitRepo(t)
	commit(t, src, "first", map[string]string{"README": "hello\n"})
	git(t, src, "push", "-q", remote, "main")

	// A push holds everything a push reserves, which is all there is.
	release, err := repos.Admit(context.Background(), repo.Push)
	if err != nil {
		t.Fatal(err)
	}
	out, err := testenv.TryGit(t, "", "clone", "-q", remote, filepath.Join(t.TempDir(), "busy"))
	if err == nil {
		t.Fatalf("clone succeeded while the instance was full: %s", out)
	}
	if !strings.Contains(out, "this server is busy") {
		t.Fatalf("Git did not show why the clone was refused:\n%s", out)
	}
	commit(t, src, "second", map[string]string{"README": "again\n"})
	out, err = testenv.TryGit(t, src, "push", "-q", remote, "main")
	if err == nil {
		t.Fatalf("push succeeded while the instance was full: %s", out)
	}
	if !strings.Contains(out, "this server is busy") {
		t.Fatalf("Git did not show why the push was refused:\n%s", out)
	}
	resp, err := http.Post(remote+"/git-upload-pack", "application/x-git-upload-pack-request", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Retry-After") == "" {
		t.Fatalf("refusal without Retry-After: %s", resp.Status)
	}

	release()
	git(t, "", "clone", "-q", remote, filepath.Join(t.TempDir(), "free"))
}
