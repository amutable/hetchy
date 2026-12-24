package repo

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"slices"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/oid"
)

// heldIDs bounds the object ids a full clone holds of its earlier packs
// (33 bytes each in memory: 17 MiB).
const heldIDs = 512 << 10

// writeAll writes, as one pack, every object of every pack the snapshot
// lists: a full clone, with no walk of history and no list of what to
// send. Packs are copied in turn, each in stored order (reading its entry
// list straight through), through pack reuse: whole objects and reference
// deltas verbatim, offset deltas with their base offset rewritten. An
// object also held by an earlier pack is sent once (an index lookup, so no
// set of every object is kept); an offset delta whose base was so skipped
// is sent whole. Memory does not grow with the repository: only entries
// not copied as stored are remembered.
//
// Counting, before the pack's header can be written, reads every id of
// every pack but the first; prog hears how it goes ("Counting objects").
func (s *Snapshot) writeAll(w io.Writer, prog Progress) error {
	s.Storer.mu.RLock()
	packs := slices.Clone(s.Storer.packs)
	s.Storer.mu.RUnlock()
	return s.writePacks(w, packs, prog)
}

// writePacks writes, as one pack, every object of packs, each once, as
// writeAll does for all of a snapshot's packs. Each stored pack is
// self-contained, so any subset of them makes a self-contained pack.
func (s *Snapshot) writePacks(w io.Writer, packs []*readPack, prog Progress) error {
	// The ids of packs that are checked against (every pack but the last),
	// held sorted while they fit heldIDs: a clone looks up every object of
	// every later pack in them, twice, which through the block cache cost
	// seconds a million (41 s before a clone of ten million
	// objects began). Packs over the budget are searched in place.
	held := make([][]oid.ID, len(packs))
	budget := heldIDs
	for i, q := range packs[:max(len(packs)-1, 0)] {
		if q.idx.count > int64(budget) {
			continue
		}
		ids := make([]oid.ID, 0, q.idx.count)
		if err := q.idx.eachID(func(h oid.ID) error { ids = append(ids, h); return nil }); err != nil {
			return err
		}
		held[i] = ids // eachID gives them in order
		budget -= len(ids)
	}
	// dup reports whether an earlier pack holds h.
	dup := func(i int, h oid.ID) (bool, error) {
		for j, q := range packs[:i] {
			if held[j] != nil {
				if _, ok := slices.BinarySearchFunc(held[j], h, oid.ID.Compare); ok {
					return true, nil
				}
				continue
			}
			if _, ok, err := q.idx.find(h); ok || err != nil {
				return ok, err
			}
		}
		return false, nil
	}
	var count int64
	counting := &ticker{p: prog, stage: "Counting objects"}
	for _, p := range packs[min(1, len(packs)):] {
		counting.total += p.idx.count
	}
	for i, p := range packs {
		if i == 0 {
			count += p.idx.count
			continue
		}
		err := p.idx.eachID(func(h oid.ID) error {
			counting.tick()
			d, err := dup(i, h)
			if !d {
				count++
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	counting.end()
	if count > 1<<32-1 {
		return fmt.Errorf("%d objects are more than one pack can hold", count)
	}

	bw := bufio.NewWriterSize(w, 64<<10)
	sum := s.Format.New()
	out := &countWriter{w: io.MultiWriter(bw, sum)}
	var head [12]byte
	copy(head[:], "PACK")
	binary.BigEndian.PutUint32(head[4:], 2)
	binary.BigEndian.PutUint32(head[8:], uint32(count))
	if _, err := out.Write(head[:]); err != nil {
		return err
	}
	for i, p := range packs {
		if err := s.copyPack(out, p, func(h oid.ID) (bool, error) { return dup(i, h) }); err != nil {
			return err
		}
	}
	if _, err := bw.Write(sum.Sum(nil)); err != nil {
		return err
	}
	return bw.Flush()
}

// shift is where, from a stored offset on, entries land in the new pack:
// at their stored offset plus by.
type shift struct {
	from, by int64
}

// copyPack copies a stored pack's entries to out in stored order, leaving
// out those skip says are sent already.
//
// An entry copied as stored lands at its stored offset plus a shift, which
// changes only after an entry is skipped or written at another length; so
// the shifts, and the skipped entries, are all that is kept to find where
// an offset delta's base went.
func (s *Snapshot) copyPack(out *countWriter, p *readPack, skip func(oid.ID) (bool, error)) error {
	shifts := []shift{{0, out.n - 12}}
	var skipped []int64
	// at returns where the entry at stored offset off went, or false if
	// it was skipped.
	at := func(off int64) (int64, bool) {
		if _, ok := slices.BinarySearch(skipped, off); ok {
			return 0, false
		}
		i, ok := slices.BinarySearchFunc(shifts, off, func(s shift, o int64) int { return cmpInt64(s.from, o) })
		if !ok {
			i--
		}
		return off + shifts[i].by, true
	}
	return p.entries.each(func(ent packEntryRecord, end int64) error {
		err := s.copyOne(out, p, ent, end, skip, at, &skipped)
		if err != nil {
			return fmt.Errorf("object %s: %w", ent.hash, err)
		}
		if by := out.n - end; by != shifts[len(shifts)-1].by {
			shifts = append(shifts, shift{end, by})
		}
		return nil
	})
}

// copyOne copies one entry for copyPack.
func (s *Snapshot) copyOne(out *countWriter, p *readPack, ent packEntryRecord, end int64,
	skip func(oid.ID) (bool, error), at func(int64) (int64, bool), skipped *[]int64) error {
	if ok, err := skip(ent.hash); err != nil {
		return err
	} else if ok {
		*skipped = append(*skipped, ent.offset)
		return nil
	}
	e, err := readEntryHeader(p.raw, ent.offset, end, p.format)
	if err != nil {
		return err
	}
	if e.typ != plumbing.OFSDeltaObject {
		// Whole objects, and reference deltas, whose base is sent too:
		// every object is.
		return copyEntry(out, p, ent.offset, e, nil, ent.crc)
	}
	base, ok := at(e.base)
	if !ok {
		return s.writeWhole(out, ent.hash)
	}
	var hdr []byte
	if rel := out.n - base; rel != ent.offset-e.base {
		hdr = ofsHeader(e.size, rel)
	}
	return copyEntry(out, p, ent.offset, e, hdr, ent.crc)
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
