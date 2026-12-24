package manifest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

var now = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

func clock() time.Time { return now }

func TestCreateAndLoad(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	m, ver, err := manifest.Load(ctx, s, "r")
	if err != nil || ver != "" || len(m.Refs) != 0 {
		t.Fatalf("Load of new repo = %+v, %q, %v", m, ver, err)
	}
	_, err = manifest.Update(ctx, s, "r", clock, func(m *manifest.Manifest) error {
		m.Head = "refs/heads/main"
		m.Refs["refs/heads/main"] = "aaaa"
		m.Packs = append(m.Packs, "pack-1")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m, ver, err = manifest.Load(ctx, s, "r")
	if err != nil || ver == "" {
		t.Fatalf("Load = %q, %v", ver, err)
	}
	if m.Head != "refs/heads/main" || m.Refs["refs/heads/main"] != "aaaa" || len(m.Packs) != 1 {
		t.Fatalf("Load = %+v", m)
	}
}

// Every concurrent update is applied exactly once, none lost.
func TestConcurrentUpdates(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	const n = 8
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := manifest.Update(ctx, s, "r", clock, func(m *manifest.Manifest) error {
				c, _ := strconv.Atoi(m.Refs["refs/counter"])
				m.Refs["refs/counter"] = strconv.Itoa(c + 1)
				m.Refs[fmt.Sprintf("refs/heads/w%d", i)] = "x"
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	m, _, err := manifest.Load(ctx, s, "r")
	if err != nil {
		t.Fatal(err)
	}
	if m.Refs["refs/counter"] != strconv.Itoa(n) || len(m.Refs) != n+1 {
		t.Fatalf("after %d updates: %v", n, m.Refs)
	}
}

// A compare-and-swap check made inside fn sees the state the write replaces:
// "only if the branch is still where I read it" cannot be slipped past.
func TestConditionalOnBranchUnchanged(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	set := func(commit string) {
		t.Helper()
		if _, err := manifest.Update(ctx, s, "r", clock, func(m *manifest.Manifest) error {
			m.Refs["refs/heads/main"] = commit
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	set("c1")
	read, _, _ := manifest.Load(ctx, s, "r")
	seen := read.Refs["refs/heads/main"]
	set("c2") // someone else moves the branch

	errMoved := errors.New("branch moved")
	_, err := manifest.Update(ctx, s, "r", clock, func(m *manifest.Manifest) error {
		if m.Refs["refs/heads/main"] != seen {
			return errMoved
		}
		m.Refs["refs/heads/main"] = "c3"
		return nil
	})
	if !errors.Is(err, errMoved) {
		t.Fatalf("Update = %v, want errMoved", err)
	}
	m, _, _ := manifest.Load(ctx, s, "r")
	if m.Refs["refs/heads/main"] != "c2" {
		t.Fatalf("branch = %s, want c2 (refused write must change nothing)", m.Refs["refs/heads/main"])
	}
}

func TestIdempotencyRecordsExpire(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	_, err := manifest.Update(ctx, s, "r", clock, func(m *manifest.Manifest) error {
		m.Idempotency = map[string]manifest.Record{
			"old": {Ref: "refs/heads/main", Commit: "c1", At: now.Add(-manifest.RecordTTL - time.Minute)},
			"new": {Ref: "refs/heads/main", Commit: "c2", At: now.Add(-time.Minute)},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m, _, _ := manifest.Load(ctx, s, "r")
	if _, ok := m.Idempotency["old"]; ok {
		t.Error("expired record kept")
	}
	if m.Idempotency["new"].Commit != "c2" {
		t.Errorf("live record lost: %+v", m.Idempotency)
	}
}

// lossy acknowledges a manifest write as failed even though it landed, as a
// timed-out request or a retried one that hits its own earlier success would.
type lossy struct {
	store.Store
	fail int
}

func (l *lossy) Put(ctx context.Context, key string, r io.Reader, cond store.Condition) (store.Object, error) {
	o, err := l.Store.Put(ctx, key, r, cond)
	if err == nil && l.fail > 0 {
		l.fail--
		return store.Object{}, store.ErrPrecondition
	}
	return o, err
}

// A writer told its write failed, when it had in fact landed, recognises it
// and does not apply its change a second time.
func TestAmbiguousFailureNotReapplied(t *testing.T) {
	ctx := context.Background()
	s := &lossy{Store: memstore.New(), fail: 1}
	calls := 0
	_, err := manifest.Update(ctx, s, "r", clock, func(m *manifest.Manifest) error {
		calls++
		c, _ := strconv.Atoi(m.Refs["refs/counter"])
		m.Refs["refs/counter"] = strconv.Itoa(c + 1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m, _, _ := manifest.Load(ctx, s, "r")
	if calls != 1 || m.Refs["refs/counter"] != "1" {
		t.Fatalf("fn called %d times, counter %s; want 1 and 1", calls, m.Refs["refs/counter"])
	}
}

// overtaken is lossy, and lets another writer land on top before the first
// one learns of its failure — the counterexample TLC found against keeping
// only the last writer's id (specs/hazards/LastWriterOnly.cfg).
type overtaken struct {
	store.Store
	fail  int
	other func()
}

func (o *overtaken) Put(ctx context.Context, key string, r io.Reader, cond store.Condition) (store.Object, error) {
	obj, err := o.Store.Put(ctx, key, r, cond)
	if err == nil && o.fail > 0 {
		o.fail--
		o.other()
		return store.Object{}, store.ErrPrecondition
	}
	return obj, err
}

func TestAmbiguousFailureThenOvertaken(t *testing.T) {
	ctx := context.Background()
	base := memstore.New()
	set := func(s store.Store, ref, from, to string) error {
		_, err := manifest.Update(ctx, s, "r", clock, func(m *manifest.Manifest) error {
			if m.Refs[ref] != from {
				return errRejected
			}
			m.Refs[ref] = to
			return nil
		})
		return err
	}
	if err := set(base, "refs/heads/main", "", "c1"); err != nil {
		t.Fatal(err)
	}
	s := &overtaken{Store: base, fail: 1, other: func() {
		// Another writer (an API commit) moves the branch on.
		if err := set(base, "refs/heads/main", "c2", "c3"); err != nil {
			t.Error(err)
		}
	}}
	// A push c1 -> c2 lands, is reported as failed, and is overtaken.
	if err := set(s, "refs/heads/main", "c1", "c2"); err != nil {
		t.Fatalf("push answered %v; it was applied, so it must succeed", err)
	}
	m, _, _ := manifest.Load(ctx, base, "r")
	if m.Refs["refs/heads/main"] != "c3" {
		t.Fatalf("branch = %s, want c3", m.Refs["refs/heads/main"])
	}
}

var errRejected = errors.New("rejected: ref moved")

func TestTooSlow(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	ticks := []time.Time{now, now.Add(manifest.MaxUpdate + time.Second)}
	slow := func() time.Time { tt := ticks[0]; ticks = ticks[1:]; return tt }
	_, err := manifest.Update(ctx, s, "r", slow, func(m *manifest.Manifest) error { return nil })
	if !errors.Is(err, manifest.ErrTooSlow) {
		t.Fatalf("Update = %v, want ErrTooSlow", err)
	}
	if _, ver, _ := manifest.Load(ctx, s, "r"); ver != "" {
		t.Fatal("a too-slow update wrote the manifest")
	}
}

func TestWriterIDsExpire(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	at := now
	tick := func() time.Time { return at }
	for range 3 {
		if _, err := manifest.Update(ctx, s, "r", tick, func(*manifest.Manifest) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	at = now.Add(manifest.WriterTTL + time.Minute)
	if _, err := manifest.Update(ctx, s, "r", tick, func(*manifest.Manifest) error { return nil }); err != nil {
		t.Fatal(err)
	}
	m, _, _ := manifest.Load(ctx, s, "r")
	if len(m.Writers) != 1 {
		t.Fatalf("%d writer ids kept, want only the latest", len(m.Writers))
	}
}

// stored returns the manifest of r as it is stored.
func stored(t *testing.T, s store.Store) string {
	t.Helper()
	b, _, err := store.ReadAll(context.Background(), s, manifest.Key("r"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func storeManifest(t *testing.T, s store.Store, text string) {
	t.Helper()
	if _, err := s.Put(context.Background(), manifest.Key("r"), strings.NewReader(text), store.Condition{}); err != nil {
		t.Fatal(err)
	}
}

func touch(s store.Store) error {
	_, err := manifest.Update(context.Background(), s, "r", clock, func(m *manifest.Manifest) error {
		m.Refs["refs/heads/touched"] = "x"
		return nil
	})
	return err
}

// The first write of a repository records the storage format, and a stored
// manifest that records none, or an impossible one, is refused and left as
// it is.
func TestFormatRecorded(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	if err := touch(s); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(stored(t, s)), &m); err != nil || m["format"] != float64(1) {
		t.Fatalf("the first write stored %v (%v), want format 1", m, err)
	}

	for _, text := range []string{
		`{"head":"","refs":{},"packs":null}`,
		`{"format":null,"head":"","refs":{},"packs":null}`,
		`{"format":0,"head":"","refs":{},"packs":null}`,
		`{"format":-1,"head":"","refs":{},"packs":null}`,
		`{}`,
	} {
		storeManifest(t, s, text)
		if _, _, err := manifest.Load(ctx, s, "r"); err == nil || !strings.Contains(err.Error(), "records no storage format") {
			t.Errorf("Load of %s = %v, want it refused", text, err)
		}
		if err := touch(s); err == nil || !strings.Contains(err.Error(), "records no storage format") {
			t.Errorf("Update of %s = %v, want it refused", text, err)
		}
		if got := stored(t, s); got != text {
			t.Errorf("a refused update changed %s to %s", text, got)
		}
	}
}

// A manifest in a newer format is refused, whatever its fields hold by then,
// and left as it is.
func TestNewerFormatRefused(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	text := `{"format":2,"refs":["not","a","map"]}`
	storeManifest(t, s, text)
	_, _, lerr := manifest.Load(ctx, s, "r")
	for op, err := range map[string]error{"Load": lerr, "Update": touch(s)} {
		var newer *manifest.NewerFormatError
		if !errors.As(err, &newer) || *newer != (manifest.NewerFormatError{Repo: "r", Format: 2, Known: 1}) {
			t.Errorf("%s = %#v, want a NewerFormatError", op, err)
		}
	}
	if got := stored(t, s); got != text {
		t.Errorf("a refused update changed the manifest to %s", got)
	}
}

// A top-level field this server does not know is kept byte for byte by its
// writes, and the ones it knows are stored as they always are.
func TestUnknownFieldsKept(t *testing.T) {
	s := memstore.New()
	storeManifest(t, s, `{"zebra": {"b" : 1,  "a":"<&>\u00e9", "n": 1.0e2}, "format":1, "head":"h",
		"refs":{}, "aardvark":[ 1, 2 ], "Packs":null, "packs":["p"]}`)
	for range 2 {
		if err := touch(s); err != nil {
			t.Fatal(err)
		}
	}
	got := stored(t, s)
	before, after, _ := strings.Cut(got, `"writers":{`)
	_, after, _ = strings.Cut(after, "}")
	if want := `{"format":1,"head":"h","refs":{"refs/heads/touched":"x"},"packs":["p"],`; before != want {
		t.Errorf("known fields stored as %s, want %s", before, want)
	}
	if want := `,"Packs":null,"aardvark":[ 1, 2 ],"zebra":{"b" : 1,  "a":"<&>\u00e9", "n": 1.0e2}}`; after != want {
		t.Errorf("unknown fields stored as %s, want %s", after, want)
	}
	if !json.Valid([]byte(got)) {
		t.Errorf("stored manifest is not JSON: %s", got)
	}
}

// A write reported failed, after which a newer server has written, says the
// repository is newer rather than being retried or hiding why.
func TestAmbiguousFailureThenNewer(t *testing.T) {
	base := memstore.New()
	s := &overtaken{Store: base, fail: 1, other: func() { storeManifest(t, base, `{"format":2}`) }}
	var newer *manifest.NewerFormatError
	if err := touch(s); !errors.As(err, &newer) {
		t.Fatalf("Update = %v, want a NewerFormatError", err)
	}
	if got := stored(t, base); got != `{"format":2}` {
		t.Fatalf("the newer manifest became %s", got)
	}
}
