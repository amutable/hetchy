package repo_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
)

// A force push under ConfirmNonFastForward is applied only when the same
// pusher pushes the same update again within the window, and the
// confirmation is used up (specs/ForcePushConfirm.tla): another pusher's
// repeat does not confirm it, an expired one does not, and a used one does
// not confirm the same rewrite later.
func TestConfirmForcePush(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	data, commits := deltaPack(t)
	if _, err := repos.Push(ctx, "r", []repo.Command{{New: commits[11], Ref: "refs/heads/main"}}, bytes.NewReader(data), repo.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	push := func(who string, old, new oid.ID) repo.Result {
		t.Helper()
		res, err := repos.Push(ctx, "r", []repo.Command{{Old: old, New: new, Ref: "refs/heads/main"}}, nil,
			repo.PushOptions{NonFastForward: repo.ConfirmNonFastForward, Pusher: who})
		if err != nil {
			t.Fatal(err)
		}
		return res[0]
	}
	awaits := func(r repo.Result, what string) {
		t.Helper()
		if !r.AwaitsConfirm || r.Err == "" {
			t.Fatalf("%s: %+v, want refused pending confirmation", what, r)
		}
	}
	applied := func(r repo.Result, what string) {
		t.Helper()
		if r.Err != "" || r.AwaitsConfirm {
			t.Fatalf("%s: %+v, want applied", what, r)
		}
	}

	r := push("ada", commits[11], commits[2])
	awaits(r, "first rewind")
	if r.Removed != 9 {
		t.Errorf("rewind from commit 11 to 2 removes %d commits, want 9", r.Removed)
	}
	awaits(push("bob", commits[11], commits[2]), "another pusher repeating it")
	applied(push("ada", commits[11], commits[2]), "the same pusher repeating it")

	// The confirmation is used up: the same rewrite later must be
	// confirmed again.
	applied(push("ada", commits[2], commits[11]), "fast-forward back")
	awaits(push("ada", commits[11], commits[2]), "the same rewrite again, after its confirmation was used")
	applied(push("ada", commits[11], commits[2]), "confirmed")

	// It expires.
	applied(push("ada", commits[2], commits[11]), "fast-forward back")
	awaits(push("ada", commits[11], commits[3]), "a rewind")
	clk.add(manifest.ConfirmWindow + time.Second)
	awaits(push("ada", commits[11], commits[3]), "repeated after the window")
	applied(push("ada", commits[11], commits[3]), "repeated within the new window")
}
