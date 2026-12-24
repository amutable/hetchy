package repo_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// laggyStore answers every read after a delay, as a remote store does, so
// that requests arriving together overlap.
type laggyStore struct{ store.Store }

const lag = 20 * time.Millisecond

func (s laggyStore) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	time.Sleep(lag)
	return s.Store.Get(ctx, key)
}

func (s laggyStore) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	time.Sleep(lag)
	return s.Store.GetRange(ctx, key, off, n)
}

func (s laggyStore) Stat(ctx context.Context, key string) (store.Object, error) {
	time.Sleep(lag)
	return s.Store.Stat(ctx, key)
}

// Requests that arrive together after a push share the loads of the new
// manifest and pack: together they read what one of them alone would,
// besides each revalidating the manifest.
func TestConcurrentOpensShareLoads(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	pusher := &repo.Repos{Store: mem}
	src := testenv.GitRepo(t)
	push := func(branch string, files map[string]string) oid.ID {
		t.Helper()
		head := testenv.Commit(t, src, branch, files)
		cmd := exec.Command("sh", "-c", "git rev-list --objects "+head+" --not --remotes=pushed | git pack-objects --stdout > p.pack && git update-ref refs/remotes/pushed/x "+head)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		f, err := os.Open(filepath.Join(src, "p.pack"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		res, err := pusher.Push(ctx, "r", []repo.Command{{New: oid.MustParseAny(head), Ref: "refs/heads/" + branch}}, f, repo.PushOptions{})
		if err != nil || res[0].Err != "" {
			t.Fatalf("Push = %+v, %v", res, err)
		}
		return oid.MustParseAny(head)
	}
	// open opens n snapshots at once, each checking it has want, and
	// returns the data reads (not Stats) they made between them.
	open := func(r *repo.Repos, ms *store.Metered, n int, want oid.ID) int64 {
		t.Helper()
		before := ms.Total.Reads.Load() - ms.Total.Stats.Load()
		var wg sync.WaitGroup
		errs := make(chan error, n)
		start := make(chan struct{})
		for range n {
			wg.Go(func() {
				<-start
				s, err := r.Open(ctx, "r")
				if err != nil {
					errs <- err
					return
				}
				defer s.Close()
				if !s.Has(want) {
					errs <- errors.New("snapshot lacks the pushed commit")
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		return ms.Total.Reads.Load() - ms.Total.Stats.Load() - before
	}

	first := push("main", map[string]string{"a": "1", "d/b": "2"})
	// Two instances, each with the first push's state cached.
	msAlone, msTogether := &store.Metered{Store: laggyStore{mem}}, &store.Metered{Store: laggyStore{mem}}
	alone, together := &repo.Repos{Store: msAlone}, &repo.Repos{Store: msTogether}
	open(alone, msAlone, 1, first)
	open(together, msTogether, 1, first)

	second := push("next", map[string]string{"c": "3"})
	one := open(alone, msAlone, 1, second)
	many := open(together, msTogether, 16, second)
	if one == 0 {
		t.Fatal("opening after a push read nothing new")
	}
	if many > one {
		t.Fatalf("16 requests at once read %d times, one alone %d", many, one)
	}
}
