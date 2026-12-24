package repo

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"testing"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// An incremental fetch reads about as many commits as it sends, not the
// whole history behind what the client has.
func TestPaintReadsOnlyNewHistory(t *testing.T) {
	ctx := context.Background()
	src := testenv.GitRepo(t)
	var commits []oid.ID
	for i := range 300 {
		commits = append(commits, oid.MustParseAny(testenv.Commit(t, src, fmt.Sprint(i), map[string]string{"f": fmt.Sprint(i)})))
	}
	head := commits[len(commits)-1]
	cmd := exec.Command("sh", "-c", "git rev-list --objects --all | git pack-objects --stdout --delta-base-offset")
	cmd.Dir = src
	var pack bytes.Buffer
	cmd.Stdout = &pack
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	repos := &Repos{Store: memstore.New()}
	if _, err := repos.Push(ctx, "r", []Command{{New: head, Ref: "refs/heads/main"}}, &pack, PushOptions{}); err != nil {
		t.Fatal(err)
	}
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()

	client := commits[289]
	read := map[oid.ID]bool{}
	had, err := snap.paint([]oid.ID{head}, []oid.ID{client}, func(h oid.ID) (*gitobj.Commit, error) {
		read[h] = true
		return snap.commit(h)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !had[client] {
		t.Fatal("the client's own commit is not had")
	}
	// The ten new commits, the client's, and some below it while the walk
	// settles: the test's commits share one timestamp, so the walk from
	// the want runs ahead of the one from the have. Bounded by what is
	// new, not by the 300 behind it.
	if len(read) > 40 {
		t.Errorf("painting read %d of 300 commits to find what a client 10 commits behind has", len(read))
	}

	plan, err := snap.PlanFetch(&FetchRequest{Wants: []oid.ID{head}, Haves: []oid.ID{client}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Objects) != 30 { // ten commits, each with its tree and blob
		t.Errorf("plan sends %d objects, want 30", len(plan.Objects))
	}
}
