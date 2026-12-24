package repo_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
)

// setField sets one top-level field of the JSON object at key.
func setField(t *testing.T, s store.Store, key, field string, value any) {
	t.Helper()
	ctx := context.Background()
	b, _, err := store.ReadAll(ctx, s, key)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m[field], err = json.Marshal(value); err != nil {
		t.Fatal(err)
	}
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, key, bytes.NewReader(b), store.Condition{}); err != nil {
		t.Fatal(err)
	}
}

// contents returns every object of repository r.
func contents(t *testing.T, s store.Store) map[string]string {
	t.Helper()
	all := map[string]string{}
	for _, k := range keys(t, s, "repos/r/") {
		b, _, err := store.ReadAll(context.Background(), s, k)
		if err != nil {
			t.Fatal(err)
		}
		all[k] = string(b)
	}
	return all
}

func wantNewer(t *testing.T, what string, err error, format, known int) {
	t.Helper()
	var newer *manifest.NewerFormatError
	if !errors.As(err, &newer) {
		t.Errorf("%s = %v, want a NewerFormatError", what, err)
		return
	}
	if newer.Repo != "r" || newer.Format != format || newer.Known != known || !strings.Contains(err.Error(), "update this server") {
		t.Errorf("%s: %+v: %v", what, newer, err)
	}
}

// abandon stores an upload's chunks with no descriptor.
func abandon(t *testing.T, s store.Store) {
	t.Helper()
	if _, err := s.Put(context.Background(), manifest.ChunkKey("r", "0123456789abcdef", 0), strings.NewReader("x"), store.Condition{}); err != nil {
		t.Fatal(err)
	}
}

// A repository whose manifest is in a newer format is refused by every
// operation, on an instance that read it before as on a fresh one, and
// nothing of it is written or deleted, garbage included.
func TestNewerManifestRefused(t *testing.T) {
	ctx := context.Background()
	repos, clk := newClockedRepos(t)
	for i := range repo.ConsolidateAbove + 1 {
		commit(t, repos, "r", "f", strings.Repeat("x", i))
	}
	p, head := pack(t)
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := snap.WritePack(ctx, p); err != nil { // never listed
		t.Fatal(err)
	}
	snap.Close()
	abandon(t, repos.Store)
	clk.add(manifest.GCGrace + time.Hour)
	setField(t, repos.Store, manifest.Key("r"), "format", 2)
	before := contents(t, repos.Store)

	for name, r := range map[string]*repo.Repos{"warm": repos, "fresh": {Store: repos.Store, Now: clk.now}} {
		_, err := r.Open(ctx, "r")
		wantNewer(t, name+" Open", err, 2, 1)
		p, _ := pack(t)
		_, err = r.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/x"}}, p, repo.PushOptions{})
		wantNewer(t, name+" Push", err, 2, 1)
		_, err = commitTo(t, r, "r", 0, nil)
		wantNewer(t, name+" Commit", err, 2, 1)
		_, err = r.Consolidate(ctx, "r")
		wantNewer(t, name+" Consolidate", err, 2, 1)
		_, err = r.GC(ctx, "r")
		wantNewer(t, name+" GC", err, 2, 1)
	}
	if !maps.Equal(before, contents(t, repos.Store)) {
		t.Error("a refused operation changed what is stored")
	}
}

// A top-level field a newer server added is still there, as it was, after
// this one's push, commit and consolidation.
func TestUnknownFieldsSurvive(t *testing.T) {
	ctx := context.Background()
	repos, _ := newClockedRepos(t)
	commit(t, repos, "r", "f", "1")
	const later = `{"b":[1,2],"a":"1.0"}`
	setField(t, repos.Store, manifest.Key("r"), "later", json.RawMessage(later))
	check := func(after string) {
		t.Helper()
		b, _, err := store.ReadAll(ctx, repos.Store, manifest.Key("r"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"later":`+later) {
			t.Fatalf("after a %s the manifest is %s", after, b)
		}
	}
	p, head := pack(t)
	res, err := repos.Push(ctx, "r", []repo.Command{{New: head, Ref: "refs/heads/x"}}, p, repo.PushOptions{})
	if err != nil || res[0].Err != "" {
		t.Fatalf("Push = %+v, %v", res, err)
	}
	check("push")
	commit(t, repos, "r", "g", "2")
	check("commit")
	if n, err := repos.Consolidate(ctx, "r"); err != nil || n < 2 {
		t.Fatalf("Consolidate = %d, %v", n, err)
	}
	check("consolidation")
}

// A pack whose descriptor is in a newer format is refused when listed, and
// garbage collection deletes nothing beside it, listed or not: which chunks
// are the pack's is not known. In the format it knows, the same garbage goes.
func TestNewerDescriptor(t *testing.T) {
	ctx := context.Background()
	for _, listed := range []bool{false, true} {
		repos, clk := newClockedRepos(t)
		commit(t, repos, "r", "f", "1")
		p, _ := pack(t)
		snap, err := repos.Open(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		name, _, err := snap.WritePack(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if listed {
			name = snap.Manifest.Packs[0]
		}
		snap.Close()
		abandon(t, repos.Store)
		desc := manifest.PackKey("r", name, "chunks")
		known, _, err := store.ReadAll(ctx, repos.Store, desc)
		if err != nil {
			t.Fatal(err)
		}
		setField(t, repos.Store, desc, "format", 2)
		setField(t, repos.Store, desc, "chunks", "another shape")
		clk.add(manifest.GCGrace + time.Hour)
		before := contents(t, repos.Store)

		_, err = repos.GC(ctx, "r")
		wantNewer(t, "GC", err, 2, 1)
		if !maps.Equal(before, contents(t, repos.Store)) {
			t.Errorf("listed %v: GC changed what is stored", listed)
		}
		if _, err := coldOpen(t, repos.Store, "r"); listed {
			wantNewer(t, "Open", err, 2, 1)
		} else if err != nil {
			t.Errorf("Open beside an unlisted newer pack: %v", err)
		}

		if _, err := repos.Store.Put(ctx, desc, bytes.NewReader(known), store.Condition{}); err != nil {
			t.Fatal(err)
		}
		clk.add(manifest.GCGrace + time.Hour)
		rep, err := repos.GC(ctx, "r")
		if err != nil || len(rep.Deleted) != 1 || len(rep.Abandoned) != 1 || rep.Listed != 1 {
			t.Errorf("listed %v: GC of known formats = %+v, %v", listed, rep, err)
		}
	}
}
