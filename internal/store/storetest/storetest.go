// Package storetest is the conformance suite every store.Store backend must
// pass.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/store"
)

// Run runs the conformance suite. newStore returns a store and a key prefix
// that no other test uses; every key the suite writes starts with it.
func Run(t *testing.T, newStore func(t *testing.T) (store.Store, string)) {
	tests := []struct {
		name string
		fn   func(t *testing.T, s store.Store, p string)
	}{
		{"PutGet", testPutGet},
		{"NotFound", testNotFound},
		{"Overwrite", testOverwrite},
		{"IfAbsent", testIfAbsent},
		{"IfMatch", testIfMatch},
		{"IfMatchMissing", testIfMatchMissing},
		{"InvalidCondition", testInvalidCondition},
		{"GetRange", testGetRange},
		{"List", testList},
		{"Delete", testDelete},
		{"ConcurrentIfMatch", testConcurrentIfMatch},
		{"ConcurrentIfAbsent", testConcurrentIfAbsent},
		{"Empty", testEmpty},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, p := newStore(t)
			tc.fn(t, s, p+tc.name+"/")
		})
	}
}

func put(t *testing.T, s store.Store, key, data string, cond store.Condition) (store.Object, error) {
	t.Helper()
	return s.Put(context.Background(), key, strings.NewReader(data), cond)
}

func mustPut(t *testing.T, s store.Store, key, data string, cond store.Condition) store.Object {
	t.Helper()
	o, err := put(t, s, key, data, cond)
	if err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
	return o
}

func mustRead(t *testing.T, s store.Store, key string) (string, store.Object) {
	t.Helper()
	b, o, err := store.ReadAll(context.Background(), s, key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	return string(b), o
}

func testPutGet(t *testing.T, s store.Store, p string) {
	k := p + "a/b/c.txt"
	w := mustPut(t, s, k, "hello", store.Condition{})
	if w.Key != k || w.Version == "" {
		t.Fatalf("Put returned %+v", w)
	}
	got, o := mustRead(t, s, k)
	if got != "hello" {
		t.Fatalf("Get = %q, want hello", got)
	}
	if o.Version != w.Version || o.Size != 5 {
		t.Fatalf("Get object %+v, Put object %+v", o, w)
	}
	st, err := s.Stat(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != w.Version || st.Size != 5 {
		t.Fatalf("Stat = %+v, want version %q size 5", st, w.Version)
	}
	// Garbage collection ages objects by Modified, so it must be the
	// store's real write time (allowing for clock skew with the store).
	if d := time.Since(st.Modified); d < -5*time.Minute || d > 5*time.Minute {
		t.Fatalf("Stat Modified = %v, %v from now", st.Modified, d)
	}
}

func testNotFound(t *testing.T, s store.Store, p string) {
	ctx := context.Background()
	k := p + "missing"
	if _, _, err := s.Get(ctx, k); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Get: %v, want ErrNotFound", err)
	}
	if _, err := s.Stat(ctx, k); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Stat: %v, want ErrNotFound", err)
	}
	if _, err := s.GetRange(ctx, k, 0, 1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetRange: %v, want ErrNotFound", err)
	}
}

func testOverwrite(t *testing.T, s store.Store, p string) {
	k := p + "x"
	v1 := mustPut(t, s, k, "one", store.Condition{})
	v2 := mustPut(t, s, k, "two", store.Condition{})
	if v1.Version == v2.Version {
		t.Fatalf("two writes share version %q", v1.Version)
	}
	if got, _ := mustRead(t, s, k); got != "two" {
		t.Fatalf("Get = %q, want two", got)
	}
}

func testIfAbsent(t *testing.T, s store.Store, p string) {
	k := p + "x"
	mustPut(t, s, k, "first", store.Condition{IfAbsent: true})
	if _, err := put(t, s, k, "second", store.Condition{IfAbsent: true}); !errors.Is(err, store.ErrPrecondition) {
		t.Fatalf("second IfAbsent Put: %v, want ErrPrecondition", err)
	}
	if got, _ := mustRead(t, s, k); got != "first" {
		t.Fatalf("Get = %q, want first", got)
	}
}

func testIfMatch(t *testing.T, s store.Store, p string) {
	k := p + "x"
	v1 := mustPut(t, s, k, "one", store.Condition{})
	v2 := mustPut(t, s, k, "two", store.Condition{IfMatch: v1.Version})
	// v1 is now stale: a write conditioned on it must be refused.
	if _, err := put(t, s, k, "stale", store.Condition{IfMatch: v1.Version}); !errors.Is(err, store.ErrPrecondition) {
		t.Fatalf("Put with stale version: %v, want ErrPrecondition", err)
	}
	if got, o := mustRead(t, s, k); got != "two" || o.Version != v2.Version {
		t.Fatalf("Get = %q @ %q, want two @ %q", got, o.Version, v2.Version)
	}
	mustPut(t, s, k, "three", store.Condition{IfMatch: v2.Version})
	if got, _ := mustRead(t, s, k); got != "three" {
		t.Fatalf("Get = %q, want three", got)
	}
}

func testIfMatchMissing(t *testing.T, s store.Store, p string) {
	k := p + "x"
	v := mustPut(t, s, p+"other", "v", store.Condition{})
	if _, err := put(t, s, k, "data", store.Condition{IfMatch: v.Version}); !errors.Is(err, store.ErrPrecondition) {
		t.Fatalf("IfMatch on missing key: %v, want ErrPrecondition", err)
	}
	if _, err := s.Stat(context.Background(), k); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("key exists after refused write: %v", err)
	}
}

func testInvalidCondition(t *testing.T, s store.Store, p string) {
	_, err := put(t, s, p+"x", "data", store.Condition{IfAbsent: true, IfMatch: "1"})
	if !errors.Is(err, store.ErrInvalidCondition) {
		t.Fatalf("Put: %v, want ErrInvalidCondition", err)
	}
}

func testGetRange(t *testing.T, s store.Store, p string) {
	k := p + "x"
	mustPut(t, s, k, "0123456789", store.Condition{})
	for _, tc := range []struct {
		off, n int64
		want   string
	}{
		{0, 3, "012"},
		{4, 2, "45"},
		{7, -1, "789"},
		{0, -1, "0123456789"},
	} {
		r, err := s.GetRange(context.Background(), k, tc.off, tc.n)
		if err != nil {
			t.Fatalf("GetRange(%d, %d): %v", tc.off, tc.n, err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tc.want {
			t.Errorf("GetRange(%d, %d) = %q, want %q", tc.off, tc.n, b, tc.want)
		}
	}
}

func testList(t *testing.T, s store.Store, p string) {
	keys := []string{p + "a/1", p + "a/2", p + "a/sub/3", p + "b/1"}
	for _, k := range keys {
		mustPut(t, s, k, k, store.Condition{})
	}
	var got []string
	err := s.List(context.Background(), p+"a/", func(o store.Object) error {
		if o.Version == "" || o.Size != int64(len(o.Key)) || o.Modified.IsZero() {
			return fmt.Errorf("listed %+v", o)
		}
		got = append(got, o.Key)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := keys[:3]
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("List = %v, want %v", got, want)
	}

	stop := errors.New("stop")
	n := 0
	err = s.List(context.Background(), p, func(store.Object) error { n++; return stop })
	if !errors.Is(err, stop) || n != 1 {
		t.Fatalf("List with stopping fn: err %v after %d calls", err, n)
	}
}

func testDelete(t *testing.T, s store.Store, p string) {
	ctx := context.Background()
	k := p + "x"
	mustPut(t, s, k, "data", store.Condition{})
	if err := s.Delete(ctx, k); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, k); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat after Delete: %v", err)
	}
	if err := s.Delete(ctx, k); err != nil {
		t.Fatalf("Delete of missing key: %v", err)
	}
	// A deleted key is absent again.
	mustPut(t, s, k, "again", store.Condition{IfAbsent: true})
}

const writers = 8

// race runs writers concurrent Puts with the same condition and returns how
// many succeeded and the value each winner wrote.
func race(t *testing.T, s store.Store, k string, cond store.Condition) (wins int, winner string) {
	t.Helper()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		start = make(chan struct{})
	)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			v := fmt.Sprintf("writer-%d", i)
			_, err := s.Put(context.Background(), k, bytes.NewReader([]byte(v)), cond)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
				winner = v
			case errors.Is(err, store.ErrPrecondition):
			default:
				t.Errorf("writer %d: %v", i, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	return wins, winner
}

func testConcurrentIfMatch(t *testing.T, s store.Store, p string) {
	k := p + "ref"
	v := mustPut(t, s, k, "base", store.Condition{})
	wins, winner := race(t, s, k, store.Condition{IfMatch: v.Version})
	if wins != 1 {
		t.Fatalf("%d of %d compare-and-swap writers won, want exactly 1", wins, writers)
	}
	if got, _ := mustRead(t, s, k); got != winner {
		t.Fatalf("stored %q, but the winner wrote %q", got, winner)
	}
}

func testConcurrentIfAbsent(t *testing.T, s store.Store, p string) {
	k := p + "new"
	wins, winner := race(t, s, k, store.Condition{IfAbsent: true})
	if wins != 1 {
		t.Fatalf("%d of %d create-if-absent writers won, want exactly 1", wins, writers)
	}
	if got, _ := mustRead(t, s, k); got != winner {
		t.Fatalf("stored %q, but the winner wrote %q", got, winner)
	}
}

func testEmpty(t *testing.T, s store.Store, p string) {
	k := p + "empty"
	mustPut(t, s, k, "", store.Condition{IfAbsent: true})
	if got, o := mustRead(t, s, k); got != "" || o.Size != 0 {
		t.Fatalf("Get = %q size %d", got, o.Size)
	}
}
