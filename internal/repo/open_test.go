package repo_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
)

// slowStore delays reads of pack indexes and descriptors, and records how
// many were in flight at once.
type slowStore struct {
	store.Store
	mu        sync.Mutex
	inFlight  int
	maxFlight int
}

func (s *slowStore) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if strings.HasSuffix(key, ".idx") || strings.HasSuffix(key, ".chunks") {
		s.mu.Lock()
		s.inFlight++
		s.maxFlight = max(s.maxFlight, s.inFlight)
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		defer func() { s.mu.Lock(); s.inFlight--; s.mu.Unlock() }()
	}
	return s.Store.Get(ctx, key)
}

// Open loads the packs it has not cached concurrently, and keeps their
// order.
func TestOpenLoadsPacksInParallel(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	for i := range 8 {
		commit(t, repos, "r", fmt.Sprintf("f%d", i), fmt.Sprint(i))
	}
	slow := &slowStore{Store: repos.Store}
	cold := &repo.Repos{Store: slow}
	snap, err := cold.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if slow.maxFlight < 2 {
		t.Fatalf("at most %d pack loads at once", slow.maxFlight)
	}
	for i := range 8 {
		if _, err := snap.Resolve(fmt.Sprintf("main~%d", i)); err != nil {
			t.Fatalf("main~%d: %v", i, err)
		}
	}
}
