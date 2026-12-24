package repo

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/zlib"
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"

	"github.com/amutable/hetchy/internal/oid"
)

// DefaultMaxObjectBytes is the largest object a push may contain when
// none is configured. Resolving a delta holds its base, the delta and the
// result in memory, so an instance needs a few times this much.
const DefaultMaxObjectBytes = 256 << 20

// ObjectTooLargeError refuses a pack holding an object larger than the
// limit, before the object is inflated.
type ObjectTooLargeError struct {
	Offset int64
	Size   int64
	Limit  int64
}

func (e *ObjectTooLargeError) Error() string {
	return fmt.Sprintf("object at offset %d is %d bytes, over this server's limit of %d", e.Offset, e.Size, e.Limit)
}

const (
	// maxDeltaDepth matches Git's own ceiling on delta chains.
	maxDeltaDepth = 4095
	// defaultBaseCacheBytes bounds the inflated delta bases kept for
	// reuse, without a memory budget.
	defaultBaseCacheBytes = 96 << 20
	// maxRefDeltas bounds the reference deltas a pack may hold: each is
	// remembered by its base's id until resolved. Git sends offset deltas
	// to a server that accepts them, as this one does.
	maxRefDeltas = 1 << 18
)

// indexer builds a pack's index in two passes over it, like Git's
// index-pack: forward once, hashing whole objects and reading each delta's
// header; then over the entries again in pack order, resolving each delta
// from its base. Every object's size, and every delta's result size, is
// checked against the limit before anything is inflated.
//
// Nothing it keeps grows with the pack, beyond a budget: the entries of
// the first pass, the base offsets deltas name, and the finished entries,
// sorted by offset (the entry list) and by id (the index), are held in
// memory up to the budget and spilled to the store beyond it. Only
// reference deltas, which Git does not send here, are remembered in
// memory, and their number is bounded.
type indexer struct {
	sc  *packScanner
	max int64
	// pack reads the pack at offsets, once it has all been read through;
	// size is how much of it there is.
	pack io.ReaderAt
	size int64

	count uint32
	// deltas counts the pack's deltas, for resolving's progress.
	deltas    int64
	prog      Progress
	resolving *ticker

	// deferred holds the reference deltas whose bases were not resolved
	// when they were reached, for a later round.
	deferred []packEntryRecord
	// Resolving's buffers, reused from one object to the next: the
	// compressed bytes, and the decompressor.
	buf []byte
	z   io.ReadCloser
	// first holds the first pass's records in pack order: whole objects
	// with their ids, deltas (marked) with none yet.
	first *spill
	// bases holds every offset an offset delta names as its base.
	bases *sorter
	// refWanted holds the ids reference deltas name as bases; refBases
	// maps each to its object's offset once that object is resolved.
	refWanted map[oid.ID]bool
	refBases  map[oid.ID]int64
	// format is the pack's object format.
	format oid.Format

	// The finished entries, by offset and by id, and how many ids begin
	// with each byte.
	byOffset, byID *sorter
	fanout         [256]uint32
	// graph holds the pack's commits' graph records, by id.
	graph *sorter

	cache      map[int64]*list.Element // offset → *cached
	lru        list.List
	cacheBytes int
	cacheMax   int
}

type cached struct {
	offset int64
	typ    plumbing.ObjectType
	data   []byte
}

// deltaFlag marks a first-pass record as a delta, in its offset's top bit.
const deltaFlag = 1 << 63

// indexed is an indexed pack: what writing its index and entry list needs.
type indexed struct {
	checksum oid.ID
	count    int64
	fanout   [256]uint32
	byOffset *sorter
	byID     *sorter
	graph    *sorter
	// writing reports writing the index and entry list, in objects: three
	// passes over the entries for the index, one for the entry list.
	writing *ticker
}

func cmpOffset(a, b []byte) int { return bytes.Compare(a[:8], b[:8]) }

// cmpID orders entries by id, then offset (so a repeated id is adjacent).
func cmpID(a, b []byte) int {
	if c := bytes.Compare(a[12:], b[12:]); c != 0 {
		return c
	}
	return cmpOffset(a, b)
}

// packInput is a pack being received: read forward once, through the
// first pass, then at offsets, to resolve deltas.
type packInput interface {
	io.ReadSeeker
	io.ReaderAt
}

// indexPack reads a pack of object format f from r and indexes it,
// spilling to set beyond sz.Spill bytes and keeping up to sz.Bases of
// delta bases. It refuses objects over sz.MaxObject bytes, and thin packs.
// Once the pack has been read through, it calls afterScan (if not nil),
// whose error it returns as it is; then it tells prog how resolving
// deltas, and later writing the index, go.
func indexPack(r packInput, f oid.Format, sz Sizes, set *spillSet, prog Progress, afterScan func() error) (*indexed, error) {
	budget := int(sz.Spill)
	ix := &indexer{
		sc:        newPackScanner(r, f),
		pack:      r,
		prog:      prog,
		max:       sz.MaxObject,
		cacheMax:  int(sz.Bases),
		first:     set.newSpill(budget/4, budget/4),
		bases:     set.newSorter(8, budget/8, bytes.Compare),
		byOffset:  set.newSorter(entryLen(f), budget/4, cmpOffset),
		byID:      set.newSorter(entryLen(f), budget/4, cmpID),
		graph:     set.newSorter(graphRecLen(f), budget/8, cmpGraph(f.Size())),
		refWanted: map[oid.ID]bool{},
		refBases:  map[oid.ID]int64{},
		cache:     map[int64]*list.Element{},
		format:    f,
	}
	checksum, err := ix.scan()
	if err != nil {
		return nil, err
	}
	if afterScan != nil {
		if err := afterScan(); err != nil {
			return nil, &afterScanError{err}
		}
	}
	if ix.size, err = r.Seek(0, io.SeekEnd); err != nil {
		return nil, err
	}
	if err := ix.resolve(); err != nil {
		return nil, err
	}
	var cum uint32
	for i := range ix.fanout {
		cum += ix.fanout[i]
		ix.fanout[i] = cum
	}
	return &indexed{
		checksum: checksum, count: int64(ix.count), fanout: ix.fanout, byOffset: ix.byOffset, byID: ix.byID, graph: ix.graph,
		writing: &ticker{p: prog, stage: "Writing index", total: 4 * int64(ix.count), per: 4},
	}, nil
}

// afterScanError carries the error of indexPack's afterScan, which is not
// the pack's fault.
type afterScanError struct{ err error }

func (e *afterScanError) Error() string { return e.err.Error() }
func (e *afterScanError) Unwrap() error { return e.err }

// deltaHeader keeps the start of a delta, where its sizes are.
type deltaHeader struct {
	head []byte
}

func (d *deltaHeader) Write(p []byte) (int, error) {
	if n := 20 - len(d.head); n > 0 {
		d.head = append(d.head, p[:min(n, len(p))]...)
	}
	return len(p), nil
}

// sizes returns a delta's base and result sizes.
func (d *deltaHeader) sizes() (base, result int64, err error) {
	b := d.head
	for _, v := range []*int64{&base, &result} {
		var x uint64
		var shift uint
		for {
			if len(b) == 0 || shift > 56 {
				return 0, 0, errors.New("malformed delta header")
			}
			c := b[0]
			b = b[1:]
			x |= uint64(c&0x7f) << shift
			shift += 7
			if c&0x80 == 0 {
				break
			}
		}
		*v = int64(x)
	}
	return base, result, nil
}

// scan reads the pack forward once and returns its checksum.
func (ix *indexer) scan() (oid.ID, error) {
	count, err := ix.sc.header()
	if err != nil {
		return oid.ID{}, err
	}
	ix.count = count
	rec := make([]byte, entryLen(ix.format))
	for range count {
		oh, err := ix.sc.next()
		if err != nil {
			return oid.ID{}, err
		}
		if oh.size > ix.max {
			return oid.ID{}, &ObjectTooLargeError{oh.offset, oh.size, ix.max}
		}
		e := packEntryRecord{offset: oh.offset}
		switch oh.typ {
		case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
			h := oid.NewHasher(ix.format, oh.typ.String(), oh.size)
			var w io.Writer = h
			var head *cappedBuffer
			if oh.typ == plumbing.CommitObject {
				head = &cappedBuffer{}
				w = io.MultiWriter(h, head)
			}
			if e.crc, err = ix.sc.data(w, oh.size); err != nil {
				return oid.ID{}, fmt.Errorf("object at %d: %w", oh.offset, err)
			}
			e.hash = h.ID()
			if head != nil {
				if err := ix.addCommit(e.hash, head.b, oh.size <= commitHeadCap); err != nil {
					return oid.ID{}, err
				}
			}
		case plumbing.OFSDeltaObject, plumbing.REFDeltaObject:
			ix.deltas++
			if oh.typ == plumbing.OFSDeltaObject {
				if oh.base < 12 || oh.base >= oh.offset {
					return oid.ID{}, fmt.Errorf("delta at %d: base offset %d is outside the pack before it", oh.offset, oh.base)
				}
				var b [8]byte
				binary.BigEndian.PutUint64(b[:], uint64(oh.base))
				if err := ix.bases.add(b[:]); err != nil {
					return oid.ID{}, err
				}
			} else {
				if !ix.refWanted[oh.ref] && len(ix.refWanted) >= maxRefDeltas {
					return oid.ID{}, fmt.Errorf("more than %d reference deltas; this server takes offset deltas, which Git sends unless told not to", maxRefDeltas)
				}
				ix.refWanted[oh.ref] = true
			}
			var d deltaHeader
			if e.crc, err = ix.sc.data(&d, oh.size); err != nil {
				return oid.ID{}, fmt.Errorf("delta at %d: %w", oh.offset, err)
			}
			_, result, err := d.sizes()
			if err != nil {
				return oid.ID{}, fmt.Errorf("delta at %d: %w", oh.offset, err)
			}
			if result > ix.max {
				return oid.ID{}, &ObjectTooLargeError{oh.offset, result, ix.max}
			}
		}
		e.put(rec)
		if oh.typ.IsDelta() {
			rec[0] |= deltaFlag >> 56
		}
		if err := ix.first.write(rec); err != nil {
			return oid.ID{}, err
		}
	}
	checksum, err := ix.sc.checksum()
	if err != nil {
		return oid.ID{}, err
	}
	if err := ix.first.seal(); err != nil {
		return oid.ID{}, err
	}
	return checksum, nil
}

var errDeferred = errors.New("delta base not resolved yet")

// resolve goes over the first pass's records in pack order: whole objects
// are finished as they are; deltas are resolved from their bases. Walking
// the base offsets deltas name, sorted, alongside checks that each is an
// object's offset and says which objects are bases, to keep once read.
// A reference delta whose base is a delta not yet resolved waits for a
// later round.
func (ix *indexer) resolve() error {
	bases, err := ix.bases.iter()
	if err != nil {
		return err
	}
	defer bases.Close()
	nextBase := func() (int64, bool, error) {
		b, ok, err := bases.next()
		if !ok || err != nil {
			return 0, false, err
		}
		return int64(binary.BigEndian.Uint64(b)), true, nil
	}
	base, haveBase, err := nextBase()
	if err != nil {
		return err
	}

	r := ix.first.reader()
	defer r.Close()
	br := bufio.NewReaderSize(r, 64<<10)
	ix.resolving = &ticker{p: ix.prog, stage: "Resolving deltas", total: ix.deltas}

	// Deltas are resolved as they are reached, in pack order. (Resolving
	// several at once was tried: on four CPUs it was no faster,
	// each delta's decompression and patching costing twice the CPU when
	// four ran together.)
	rec := make([]byte, entryLen(ix.format))
	for range ix.count {
		if _, err := io.ReadFull(br, rec); err != nil {
			return &StoreError{fmt.Errorf("reading the first pass: %w", err)}
		}
		delta := rec[0]&(deltaFlag>>56) != 0
		rec[0] &^= deltaFlag >> 56
		var e packEntryRecord
		e.get(rec, ix.format)
		if haveBase && base < e.offset {
			return fmt.Errorf("a delta's base at %d is not an object in the pack", base)
		}
		isBase := false
		for haveBase && base == e.offset {
			isBase = true
			if base, haveBase, err = nextBase(); err != nil {
				return err
			}
		}
		if !delta {
			if err := ix.finish(e); err != nil {
				return err
			}
			continue
		}
		if err := ix.resolveDelta(e, isBase); err != nil {
			return err
		}
	}
	if haveBase {
		return fmt.Errorf("a delta's base at %d is not an object in the pack", base)
	}
	// Reference deltas whose bases were not yet resolved, a round at a
	// time, until none is left or a round resolves none (a thin pack).
	deferred := ix.deferred
	for len(deferred) > 0 {
		ix.deferred = nil
		for _, e := range deferred {
			if err := ix.resolveDelta(e, false); err != nil {
				return err
			}
		}
		if len(ix.deferred) == len(deferred) {
			return ErrThinPack
		}
		deferred = ix.deferred
	}
	ix.resolving.end()
	return nil
}

// resolveDelta resolves the delta e and finishes its entry; one whose base
// is a reference delta not resolved yet is deferred to a later round.
func (ix *indexer) resolveDelta(e packEntryRecord, isBase bool) error {
	typ, data, err := ix.content(e.offset, 0, isBase)
	if errors.Is(err, errDeferred) {
		ix.deferred = append(ix.deferred, e)
		return nil
	}
	if err != nil {
		return err
	}
	e.hash = oid.Compute(ix.format, typ.String(), data)
	if ix.refWanted[e.hash] {
		ix.put(e.offset, typ, data) // a reference delta's base
	}
	if typ == plumbing.CommitObject {
		if err := ix.addCommit(e.hash, data, true); err != nil {
			return err
		}
	}
	if err := ix.finish(e); err != nil {
		return err
	}
	ix.resolving.tick()
	return nil
}

// addCommit adds the commit id's graph record, from head, its start (all of
// it if whole), unless it is a commit a graph leaves out.
func (ix *indexer) addCommit(id oid.ID, head []byte, whole bool) error {
	rec, ok := graphRecordOf(ix.format, id, head, whole)
	if !ok {
		return nil
	}
	b := make([]byte, graphRecLen(ix.format))
	rec.put(b, ix.format)
	return ix.graph.add(b)
}

// finish records a resolved entry, and notes it as a reference delta's
// base if one names it.
func (ix *indexer) finish(e packEntryRecord) error {
	if _, dup := ix.refBases[e.hash]; ix.refWanted[e.hash] && !dup {
		ix.refBases[e.hash] = e.offset
	}
	b := make([]byte, entryLen(ix.format))
	e.put(b)
	if err := ix.byOffset.add(b); err != nil {
		return err
	}
	if err := ix.byID.add(b); err != nil {
		return err
	}
	ix.fanout[e.hash.Byte(0)]++
	return nil
}

// content returns the type and inflated content of the object at off,
// resolving deltas from their bases (from the cache, or read again from
// the pack). Bases read are kept, as is the object itself if keep.
func (ix *indexer) content(off int64, depth int, keep bool) (plumbing.ObjectType, []byte, error) {
	if depth > maxDeltaDepth {
		return 0, nil, fmt.Errorf("delta chain deeper than %d", maxDeltaDepth)
	}
	if el, ok := ix.cache[off]; ok {
		ix.lru.MoveToFront(el)
		c := el.Value.(*cached)
		return c.typ, c.data, nil
	}
	typ, data, err := ix.decode(off, depth)
	if err == nil && keep {
		ix.put(off, typ, data)
	}
	return typ, data, err
}

// decode reads the object at off, and resolves it if it is a delta.
func (ix *indexer) decode(off int64, depth int) (plumbing.ObjectType, []byte, error) {
	e, err := readEntryHeader(ix.pack, off, ix.size-int64(ix.format.Size()), ix.format)
	if err != nil {
		return 0, nil, err
	}
	// The base first, so a deferred delta reads nothing more.
	var base int64
	switch e.typ {
	case plumbing.OFSDeltaObject:
		base = e.base
	case plumbing.REFDeltaObject:
		b, ok := ix.refBases[e.ref]
		if !ok {
			return 0, nil, errDeferred
		}
		base = b
	}
	data, err := ix.inflate(off, e)
	if err != nil {
		return 0, nil, err
	}
	if !e.typ.IsDelta() {
		return e.typ, data, nil
	}
	baseTyp, baseData, err := ix.content(base, depth+1, true)
	if err != nil {
		return 0, nil, err
	}
	if data, err = packfile.PatchDelta(baseData, data); err != nil {
		return 0, nil, fmt.Errorf("delta at %d: %w", off, err)
	}
	if int64(len(data)) > ix.max {
		return 0, nil, &ObjectTooLargeError{off, int64(len(data)), ix.max}
	}
	return baseTyp, data, nil
}

// reuseBelow is the largest buffer resolving keeps between objects: one
// for a large object is let go once used.
const reuseBelow = 1 << 20

// inflate returns the data of the entry at off, whose header is e. Its
// compressed bytes are read at once (zlib makes no more of e.size bytes
// than inflate's bound) and decompressed by a reader kept for the next:
// read through go-git's scanner, every byte read back was hashed again for
// the pack's checksum, and resolving a large push took twice as long.
func (ix *indexer) inflate(off int64, e *entryHeader) ([]byte, error) {
	clen := e.end - off - e.hdr
	most := min(e.size+(e.size>>16+1)*5+6, clen)
	if int64(cap(ix.buf)) < most {
		ix.buf = make([]byte, most)
	}
	buf := ix.buf[:most]
	defer func() {
		if cap(ix.buf) > reuseBelow {
			ix.buf, ix.z = nil, nil // the reader holds the buffer too
		}
	}()
	if n, err := ix.pack.ReadAt(buf, off+e.hdr); n < len(buf) {
		return nil, fmt.Errorf("reading entry at %d: %w", off, cmp.Or(err, io.ErrUnexpectedEOF))
	}
	var err error
	if ix.z == nil {
		ix.z, err = zlib.NewReader(bytes.NewReader(buf))
	} else {
		err = ix.z.(zlib.Resetter).Reset(bytes.NewReader(buf), nil)
	}
	data := make([]byte, e.size)
	if err == nil {
		_, err = io.ReadFull(ix.z, data)
	}
	if err != nil && most < clen {
		// Compressed less tightly than zlib does: read it as it streams.
		return inflate(ix.pack, off, e, e.size)
	}
	if err != nil {
		return nil, fmt.Errorf("entry at %d: %w", off, err)
	}
	return data, nil
}

// put keeps an object's content for reuse as a base.
func (ix *indexer) put(offset int64, typ plumbing.ObjectType, data []byte) {
	if _, ok := ix.cache[offset]; ok || len(data) > ix.cacheMax/4 {
		return
	}
	ix.cache[offset] = ix.lru.PushFront(&cached{offset, typ, data})
	ix.cacheBytes += len(data)
	for ix.cacheBytes > ix.cacheMax {
		el := ix.lru.Back()
		c := el.Value.(*cached)
		ix.lru.Remove(el)
		delete(ix.cache, c.offset)
		ix.cacheBytes -= len(c.data)
	}
}

// DuplicateObjectError refuses a pack that holds an object twice.
type DuplicateObjectError struct {
	ID oid.ID
}

func (e *DuplicateObjectError) Error() string {
	return fmt.Sprintf("object %s appears twice in the pack", e.ID)
}

// writeIdx writes the pack's index (Git's version 2) to w, from the
// entries sorted by id, read once for each table.
func (x *indexed) writeIdx(w io.Writer) error {
	sum := x.checksum.Format().New()
	bw := bufio.NewWriterSize(io.MultiWriter(w, sum), 64<<10)
	bw.Write(idxMagic)
	for _, n := range x.fanout {
		binary.Write(bw, binary.BigEndian, n)
	}
	// each reads every entry in id order, checking there are as many as
	// the pack holds. The three passes every index makes count towards
	// x.writing; the rare fourth, for large offsets, does not.
	passes := 0
	each := func(fn func(e *packEntryRecord) error) error {
		var n int64
		var e packEntryRecord
		passes++
		counts := passes <= 3
		err := x.byID.each(func(rec []byte) error {
			n++
			if counts {
				x.writing.tick()
			}
			e.get(rec, x.checksum.Format())
			return fn(&e)
		})
		if err == nil && n != x.count {
			err = fmt.Errorf("index has %d entries, the pack %d", n, x.count)
		}
		return err
	}
	var prev oid.ID
	first := true
	err := each(func(e *packEntryRecord) error {
		if !first && e.hash == prev {
			return &DuplicateObjectError{e.hash}
		}
		first, prev = false, e.hash
		_, err := bw.Write(e.hash.Raw())
		return err
	})
	if err != nil {
		return err
	}
	if err := each(func(e *packEntryRecord) error { return binary.Write(bw, binary.BigEndian, e.crc) }); err != nil {
		return err
	}
	var large uint32
	err = each(func(e *packEntryRecord) error {
		if e.offset < 1<<31 {
			return binary.Write(bw, binary.BigEndian, uint32(e.offset))
		}
		large++
		return binary.Write(bw, binary.BigEndian, 0x80000000|(large-1))
	})
	if err != nil {
		return err
	}
	if large > 0 {
		err = each(func(e *packEntryRecord) error {
			if e.offset < 1<<31 {
				return nil
			}
			return binary.Write(bw, binary.BigEndian, uint64(e.offset))
		})
		if err != nil {
			return err
		}
	}
	bw.Write(x.checksum.Raw())
	if err := bw.Flush(); err != nil {
		return err
	}
	_, err = w.Write(sum.Sum(nil))
	return err
}

// writeEntries writes the pack's entry list to w.
func (x *indexed) writeEntries(w io.Writer) error {
	lw, err := newEntryListWriter(w, x.count, x.checksum)
	if err != nil {
		return err
	}
	var e packEntryRecord
	n := int64(0)
	err = x.byOffset.each(func(rec []byte) error {
		n++
		x.writing.tick()
		e.get(rec, x.checksum.Format())
		return lw.add(e)
	})
	if err != nil {
		return err
	}
	if n != x.count {
		return fmt.Errorf("entry list has %d entries, the pack %d", n, x.count)
	}
	if err := lw.flush(); err != nil {
		return err
	}
	x.writing.end()
	return nil
}
