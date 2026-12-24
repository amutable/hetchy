package repo

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

// Admission: a request that will hold much memory reserves it from the
// instance's budget before it reads the store, waits a little for room,
// and is otherwise refused as busy. Under too much load an instance then
// refuses some requests instead of running out of memory and dropping
// all of them. Without a memory budget nothing is reserved.

// Work is a kind of request that reserves memory.
type Work int

const (
	// Fetch sends a pack (a clone or fetch) or reads objects (the API).
	Fetch Work = iota
	// Push receives and indexes a pack, or builds a commit.
	Push
)

func (w Work) String() string {
	if w == Push {
		return "push"
	}
	return "fetch"
}

// admitWait is how long a request waits for room before it is refused:
// long enough for a burst to queue behind requests finishing (waiters are
// admitted in turn, so a push is not passed over by clones that came
// after it), short against Git's and Cloud Run's own timeouts.
const admitWait = 30 * time.Second

// BusyError refuses a request the instance has no memory for now.
type BusyError struct {
	Work       Work
	RetryAfter time.Duration
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("this server is busy: it is serving as many requests as its memory allows; try the %s again in %d seconds",
		e.Work, int(e.RetryAfter/time.Second))
}

// ErrBusy matches any BusyError.
var ErrBusy = errors.New("busy")

func (e *BusyError) Is(target error) bool { return target == ErrBusy }

// fetchReservation is what a fetch reserves: its own working set (buffers,
// the sets of objects it plans), beside the caches every request shares.
// A clone of a million objects was measured at about 20 MiB in all,
// decoded objects included, which are now shared.
const fetchReservation = 16 << 20

// reservation is what a request of a kind reserves: for a push, a chunk,
// the spill budget, the delta bases and one large object; for a fetch,
// fetchReservation.
func (s Sizes) reservation(w Work) int64 {
	if w == Push {
		return s.Chunk + s.Spill + s.Bases + s.MaxObject
	}
	return fetchReservation
}

// admission holds the pool, and within it the share fetches may take:
// all of it but one push's reservation, so reads, however many, never take
// the room the next write needs. A fetch reserves from both, always in
// that order; a push from the pool alone.
type admission struct {
	once    sync.Once
	pool    *semaphore.Weighted
	fetches *semaphore.Weighted
	size    int64
}

// Admit reserves memory for a request of kind w, from the budget less the
// caches every request shares, waiting up to AdmitWait (default 30 s) for
// room; it returns the release to call when the request is done, or a
// *BusyError.
func (r *Repos) Admit(ctx context.Context, w Work) (func(), error) {
	a := &r.admission
	a.once.Do(func() {
		if r.MemoryBytes > 0 {
			sz := r.Sizes()
			push := sz.reservation(Push)
			a.size = max(r.MemoryBytes-sz.Cache-sz.Decoded, push)
			a.pool = semaphore.NewWeighted(a.size)
			a.fetches = semaphore.NewWeighted(max(a.size-push, sz.reservation(Fetch)))
		}
	})
	if a.pool == nil {
		return func() {}, nil
	}
	n := min(r.Sizes().reservation(w), a.size)
	wait := r.AdmitWait
	if wait <= 0 {
		wait = admitWait
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	busy := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err() // the client went away
		}
		return &BusyError{Work: w, RetryAfter: 10 * time.Second}
	}
	if w == Fetch {
		if err := a.fetches.Acquire(wctx, n); err != nil {
			return nil, busy(err)
		}
	}
	if err := a.pool.Acquire(wctx, n); err != nil {
		if w == Fetch {
			a.fetches.Release(n)
		}
		return nil, busy(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			a.pool.Release(n)
			if w == Fetch {
				a.fetches.Release(n)
			}
		})
	}, nil
}
