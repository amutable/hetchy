package repo

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"fmt"
	"io"
	"sort"

	"github.com/amutable/hetchy/internal/manifest"
)

// Spilling: what a push keeps per object (its entries, and runs of them
// sorted for the index) is held in memory up to a budget, and beyond it
// written to the store and read back in sequence. A push of a few hundred
// thousand objects never spills; a larger one costs a few dozen more store
// operations, not memory. Spilled parts are stored as the chunks of an
// upload id of their own, which no descriptor ever names, so garbage
// collection removes any a push leaves behind.

// DefaultSpillBytes is the memory a push's indexing holds before spilling,
// when neither it nor a memory budget is configured.
const DefaultSpillBytes = 64 << 20

func (r *Repos) spillBytes() int { return int(r.Sizes().Spill) }

// spillSet is the parts spilled by one push.
type spillSet struct {
	ctx   context.Context
	repos *Repos
	repo  string
	id    string
	next  int
	keys  []string
}

func newSpillSet(ctx context.Context, repos *Repos, repo string) *spillSet {
	return &spillSet{ctx: ctx, repos: repos, repo: repo, id: randomSuffix()}
}

func (s *spillSet) put(data []byte) (string, error) {
	key := manifest.ChunkKey(s.repo, s.id, s.next)
	s.next++
	if err := putFresh(s.ctx, s.repos.Store, key, bytes.NewReader(data)); err != nil {
		return "", err
	}
	s.keys = append(s.keys, key)
	return key, nil
}

// remove deletes what was spilled. Failures are left to garbage
// collection.
func (s *spillSet) remove() {
	for _, k := range s.keys {
		s.repos.Store.Delete(context.WithoutCancel(s.ctx), k)
	}
	s.keys = nil
}

// spill is a sequence of bytes written once and read in order, any number
// of times: held in memory up to limit, then written out in parts.
type spill struct {
	set   *spillSet
	limit int
	part  int
	mem   []byte
	parts []string
}

// newSpill returns a spill that holds up to limit bytes, then writes parts
// of about size bytes (at least 4 KiB, at most 8 MiB, so a large spill
// costs few store operations and little memory).
func (s *spillSet) newSpill(limit, size int) *spill {
	return &spill{set: s, limit: limit, part: min(max(size, 4<<10), 8<<20)}
}

func (s *spill) write(p []byte) error {
	s.mem = append(s.mem, p...)
	if len(s.parts) == 0 && len(s.mem) <= s.limit {
		return nil
	}
	for len(s.mem) >= s.part {
		key, err := s.set.put(s.mem[:s.part])
		if err != nil {
			return err
		}
		s.parts = append(s.parts, key)
		s.mem = append(s.mem[:0], s.mem[s.part:]...)
	}
	return nil
}

// seal writes out what is held, if the spill has spilled at all, so that
// a finished spill holds no memory.
func (s *spill) seal() error {
	if len(s.parts) == 0 && len(s.mem) <= s.limit {
		return nil
	}
	if len(s.mem) > 0 {
		key, err := s.set.put(s.mem)
		if err != nil {
			return err
		}
		s.parts = append(s.parts, key)
	}
	s.mem = nil
	return nil
}

// reader reads the spill from its start.
func (s *spill) reader() *spillReader { return &spillReader{s: s} }

type spillReader struct {
	s   *spill
	i   int
	cur io.ReadCloser
	mem *bytes.Reader
}

func (r *spillReader) Read(p []byte) (int, error) {
	for {
		if r.cur != nil {
			n, err := r.cur.Read(p)
			if err == io.EOF {
				r.cur.Close()
				r.cur = nil
				if n > 0 {
					return n, nil
				}
				continue
			}
			if err != nil {
				err = &StoreError{fmt.Errorf("reading spilled part: %w", err)}
			}
			return n, err
		}
		if r.i < len(r.s.parts) {
			key := r.s.parts[r.i]
			r.i++
			rc, _, err := r.s.set.repos.Store.Get(r.s.set.ctx, key)
			if err != nil {
				return 0, &StoreError{fmt.Errorf("reading %s: %w", key, err)}
			}
			r.cur = rc
			continue
		}
		if r.mem == nil {
			r.mem = bytes.NewReader(r.s.mem)
		}
		return r.mem.Read(p)
	}
}

func (r *spillReader) Close() error {
	if r.cur != nil {
		return r.cur.Close()
	}
	return nil
}

// sorter sorts fixed-size records by cmp: in memory up to limit bytes,
// and beyond that in sorted runs spilled and merged.
type sorter struct {
	set    *spillSet
	size   int
	cmp    func(a, b []byte) int
	limit  int
	buf    []byte
	runs   []*spill
	sorted bool
	count  int64
}

func (s *spillSet) newSorter(size, limit int, cmp func(a, b []byte) int) *sorter {
	return &sorter{set: s, size: size, cmp: cmp, limit: max(limit, size)}
}

func (s *sorter) add(rec []byte) error {
	if len(rec) != s.size {
		panic("sorter: record of the wrong size")
	}
	s.buf = append(s.buf, rec...)
	s.count++
	if len(s.buf) >= s.limit {
		return s.flush()
	}
	return nil
}

// flush sorts what is held and spills it as a run.
func (s *sorter) flush() error {
	sort.Sort(&records{b: s.buf, size: s.size, cmp: s.cmp, tmp: make([]byte, s.size)})
	run := s.set.newSpill(0, len(s.buf))
	if err := run.write(s.buf); err != nil {
		return err
	}
	if err := run.seal(); err != nil {
		return err
	}
	s.runs = append(s.runs, run)
	s.buf = s.buf[:0]
	return nil
}

// iter returns the records in order. No record may be added after it is
// first called; it may be called any number of times.
func (s *sorter) iter() (recordIter, error) {
	if len(s.runs) == 0 {
		if !s.sorted {
			sort.Sort(&records{b: s.buf, size: s.size, cmp: s.cmp, tmp: make([]byte, s.size)})
			s.sorted = true
		}
		return &memIter{b: s.buf, size: s.size}, nil
	}
	if len(s.buf) > 0 {
		if err := s.flush(); err != nil {
			return nil, err
		}
		s.buf = nil
	}
	m := &mergeIter{cmp: s.cmp}
	for _, run := range s.runs {
		r := run.reader()
		ri := &runIter{r: r, br: bufio.NewReaderSize(r, 64<<10), rec: make([]byte, s.size)}
		ok, err := ri.next()
		if err != nil {
			m.Close()
			r.Close()
			return nil, err
		}
		if ok {
			m.h = append(m.h, ri)
		} else {
			r.Close()
		}
	}
	heap.Init(m)
	return m, nil
}

// each calls fn with every record in order.
func (s *sorter) each(fn func(rec []byte) error) error {
	it, err := s.iter()
	if err != nil {
		return err
	}
	defer it.Close()
	for {
		rec, ok, err := it.next()
		if err != nil || !ok {
			return err
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
}

// recordIter yields records in order; each is valid until the next call.
type recordIter interface {
	next() ([]byte, bool, error)
	Close() error
}

type memIter struct {
	b    []byte
	size int
}

func (m *memIter) next() ([]byte, bool, error) {
	if len(m.b) == 0 {
		return nil, false, nil
	}
	rec := m.b[:m.size]
	m.b = m.b[m.size:]
	return rec, true, nil
}

func (m *memIter) Close() error { return nil }

// runIter reads one spilled run.
type runIter struct {
	r   *spillReader
	br  *bufio.Reader
	rec []byte
}

func (r *runIter) next() (bool, error) {
	_, err := io.ReadFull(r.br, r.rec)
	if err == io.EOF {
		return false, nil
	}
	if err != nil {
		return false, &StoreError{fmt.Errorf("reading a spilled run: %w", err)}
	}
	return true, nil
}

// mergeIter merges runs, a heap of each run's current record.
type mergeIter struct {
	h    []*runIter
	cmp  func(a, b []byte) int
	last []byte // the record returned last
	adv  *runIter
}

func (m *mergeIter) Len() int           { return len(m.h) }
func (m *mergeIter) Less(i, j int) bool { return m.cmp(m.h[i].rec, m.h[j].rec) < 0 }
func (m *mergeIter) Swap(i, j int)      { m.h[i], m.h[j] = m.h[j], m.h[i] }
func (m *mergeIter) Push(x any)         { m.h = append(m.h, x.(*runIter)) }
func (m *mergeIter) Pop() any {
	x := m.h[len(m.h)-1]
	m.h = m.h[:len(m.h)-1]
	return x
}

func (m *mergeIter) next() ([]byte, bool, error) {
	// Advance the run whose record was returned last.
	if ri := m.adv; ri != nil {
		m.adv = nil
		ok, err := ri.next()
		if err != nil {
			return nil, false, err
		}
		if ok {
			heap.Fix(m, 0)
		} else {
			heap.Pop(m)
			ri.r.Close()
		}
	}
	if len(m.h) == 0 {
		return nil, false, nil
	}
	m.adv = m.h[0]
	m.last = append(m.last[:0], m.h[0].rec...)
	return m.last, true, nil
}

func (m *mergeIter) Close() error {
	for _, ri := range m.h {
		ri.r.Close()
	}
	m.h = nil
	return nil
}

// records sorts fixed-size records held in one buffer, in place.
type records struct {
	b    []byte
	size int
	cmp  func(a, b []byte) int
	tmp  []byte
}

func (r *records) Len() int { return len(r.b) / r.size }
func (r *records) Less(i, j int) bool {
	return r.cmp(r.b[i*r.size:(i+1)*r.size], r.b[j*r.size:(j+1)*r.size]) < 0
}
func (r *records) Swap(i, j int) {
	a, b := r.b[i*r.size:(i+1)*r.size], r.b[j*r.size:(j+1)*r.size]
	copy(r.tmp, a)
	copy(a, b)
	copy(b, r.tmp)
}
