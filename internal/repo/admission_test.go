package repo

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Fetches, however many, never take the room the next push needs: once
// they fill all they may, a push is still admitted at once, and further
// fetches are refused as busy.
func TestPushesNotStarvedByFetches(t *testing.T) {
	ctx := context.Background()
	r := &Repos{MemoryBytes: 512 << 20, AdmitWait: 50 * time.Millisecond}
	var releases []func()
	defer func() {
		for _, rel := range releases {
			rel()
		}
	}()
	fetches := 0
	for {
		rel, err := r.Admit(ctx, Fetch)
		if errors.Is(err, ErrBusy) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, rel)
		if fetches++; fetches > 1000 {
			t.Fatal("fetches were never refused")
		}
	}
	if fetches < 4 {
		t.Fatalf("only %d fetches admitted at 512 MiB", fetches)
	}
	rel, err := r.Admit(ctx, Push)
	if err != nil {
		t.Fatalf("a push was refused after %d fetches: %v", fetches, err)
	}
	releases = append(releases, rel)
	if _, err := r.Admit(ctx, Push); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second push was admitted beyond the budget: %v", err)
	}
}
