package githttp

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// pushOutput pushes main to a fresh Hetchy over real git and returns what
// git printed, and whether the push failed.
func pushOutput(t *testing.T, repos *repo.Repos, files map[string]string) (string, bool) {
	t.Helper()
	srv := httptest.NewServer(&Handler{Repos: repos})
	t.Cleanup(srv.Close)
	src := testenv.GitRepo(t)
	testenv.Commit(t, src, "c", files)
	out, err := testenv.TryGit(t, src, "push", srv.URL+"/r.git", "main")
	if ls, lsErr := testenv.TryGit(t, src, "ls-remote", srv.URL+"/r.git"); err != nil && lsErr == nil && ls != "" {
		t.Errorf("a refused push changed the repository: %s", ls)
	}
	return out, err != nil
}

func mustSay(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(out, l) {
			t.Errorf("git did not say %q; it said:\n%s", l, out)
		}
	}
}

// What a pusher reads when an object is over the size limit: the reason,
// the sizes in their units, and how to find the object.
func TestObjectTooLargeMessage(t *testing.T) {
	repos := &repo.Repos{Store: memstore.New(), MaxObjectBytes: 4096}
	out, failed := pushOutput(t, repos, map[string]string{"big": strings.Repeat("random-ish\n", 1000)})
	if !failed {
		t.Fatalf("push over the limit succeeded:\n%s", out)
	}
	mustSay(t, out,
		"remote: hetchy: this push has an object (a file, or a version of one) of 10.7 KiB, and this server",
		"remote: hetchy: takes objects of up to 4 KiB. To list the largest in your history (bytes, id, path):",
		"remote: hetchy:   git rev-list --objects --all | git cat-file",
		"error: remote unpack failed: an object of 10.7 KiB is over this server's limit of 4 KiB",
		"! [remote rejected] main -> main (unpacker error)",
	)
	if strings.Contains(out, "offset") || strings.Contains(out, "indexing pack") {
		t.Errorf("internals reached the pusher:\n%s", out)
	}
}

// failingStore fails writes of chunks.
type failingStore struct{ store.Store }

func (f failingStore) Put(ctx context.Context, key string, r io.Reader, c store.Condition) (store.Object, error) {
	if strings.Contains(key, "/chunks/") {
		return store.Object{}, errors.New("googleapi: Error 503: backend unavailable, backendError")
	}
	return f.Store.Put(ctx, key, r, c)
}

// A store failure is the server's: the pusher is told nothing changed and
// to retry, and is not shown the store's error.
func TestStoreFailureMessage(t *testing.T) {
	repos := &repo.Repos{Store: failingStore{memstore.New()}}
	out, failed := pushOutput(t, repos, map[string]string{"f": "1"})
	if !failed {
		t.Fatalf("push succeeded with a failing store:\n%s", out)
	}
	mustSay(t, out, "error: remote unpack failed: the server could not store the pack; nothing was changed, and the push can be retried")
	if strings.Contains(out, "googleapi") || strings.Contains(out, "chunks/") {
		t.Errorf("the store's error reached the pusher:\n%s", out)
	}
}

func TestUnpackMessages(t *testing.T) {
	for _, c := range []struct {
		err      error
		status   string
		internal bool
	}{
		{&repo.ObjectTooLargeError{Size: 300 << 20, Limit: 256 << 20}, "an object of 300 MiB is over this server's limit of 256 MiB", false},
		{repo.ErrUploadTooSlow, "the push took over an hour to upload", false},
		{repo.ErrThinPack, "the pack refers to objects it does not include (a thin pack), which this server does not take", false},
		{&repo.ClientReadError{Err: io.ErrUnexpectedEOF}, "the pack did not arrive whole: unexpected EOF", false},
		{&repo.BadPackError{Err: errors.New("zlib: invalid header")}, "the pack is not a valid Git pack: zlib: invalid header", false},
		{&repo.StoreError{Err: errors.New("503")}, "the server could not store the pack; nothing was changed, and the push can be retried", true},
		{errors.New("something else"), "the server failed while taking the pack; nothing was changed, and the push can be retried", true},
	} {
		f := unpackMessage(c.err)
		if f.status != c.status || f.internal != c.internal {
			t.Errorf("%v: %q (internal %v), want %q (internal %v)", c.err, f.status, f.internal, c.status, c.internal)
		}
		if strings.Contains(f.status, "\n") {
			t.Errorf("%v: status spans lines: %q", c.err, f.status)
		}
	}
	for n, want := range map[int64]string{0: "0 bytes", 1023: "1023 bytes", 1024: "1 KiB", 1536: "1.5 KiB", 256 << 20: "256 MiB", 3 << 30: "3 GiB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
