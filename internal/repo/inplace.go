package repo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/amutable/hetchy/internal/oid"
)

// A stored pack's index and entry list are read in place, through the
// block cache, as their formats were designed to be read: only the parts a
// lookup touches are fetched, so memory does not grow with the number of
// objects a repository holds. What is loaded once per pack is a header of
// about a kilobyte.

// objectReader reads one stored object of known size through the block
// cache, in blocks of bs bytes. It is safe for concurrent use.
type objectReader struct {
	ctx   context.Context
	repos *Repos
	key   string
	size  int64
	bs    int64
}

func (o *objectReader) ReadAt(p []byte, off int64) (int, error) {
	return o.repos.readAt(o.ctx, o.key, o.size, o.bs, p, off, o.ahead())
}

// wholeBelow is the size up to which a stored object (a small pack's index
// or entry list, or its chunks) is fetched whole on its first miss: on GCS
// a read waits about 110 ms however small, and a small pack read block by
// block, a delta's chain of bases one miss after another, made most of a
// fetch's time (the new trees of a fetch, 1.2 s on Cloud Run).
const wholeBelow = largeBlock

// ahead is how far a miss fetches past what it wants: the rest of a small
// object, nothing for a large one.
func (o *objectReader) ahead() int64 {
	if o.size <= wholeBelow {
		return o.size
	}
	return 0
}

// view returns n bytes at off: a slice of the cached block when they lie in
// one, which the caller must not change, or else a copy.
func (o *objectReader) view(off, n int64) ([]byte, error) {
	if off < 0 || off+n > o.size {
		return nil, fmt.Errorf("%s: %d bytes at %d are past its end (%d)", o.key, n, off, o.size)
	}
	if b := off / o.bs; (off+n-1)/o.bs == b {
		if o.size <= wholeBelow {
			// Through readAt, which fetches the whole object on a miss.
			var one [1]byte
			if _, err := o.repos.readAt(o.ctx, o.key, o.size, o.bs, one[:], off, o.size); err != nil {
				return nil, err
			}
		}
		data, err := o.repos.block(o.ctx, o.key, b, o.bs, o.size)
		if err != nil {
			return nil, err
		}
		return data[off-b*o.bs : off-b*o.bs+n], nil
	}
	p := make([]byte, n)
	_, err := o.ReadAt(p, off)
	return p, err
}

// stream reads n bytes at off in one ranged read, bypassing the block
// cache: for reading a large part of an object once, which would otherwise
// evict what other requests use.
func (o *objectReader) stream(off, n int64) (io.ReadCloser, error) {
	if n == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	rc, err := o.repos.Store.GetRange(o.ctx, o.key, off, n)
	if err != nil {
		return nil, &StoreError{fmt.Errorf("reading %s: %w", o.key, err)}
	}
	return rc, nil
}

// Git's pack index, version 2: a header and fanout table, then the ids in
// order, their CRCs, their offsets (31 bits, or an index into a table of
// 64-bit offsets), that table, and the pack's and the index's checksums.
// Ids and checksums are the pack's object format's length (20 bytes for
// SHA-1, 32 for SHA-256); Git writes SHA-256 indexes in this version too.
const idxHeaderLen = 8 + 256*4

var idxMagic = []byte{0xff, 't', 'O', 'c', 0, 0, 0, 2}

// idxHead is what reading a pack index in place needs: its fanout table.
type idxHead struct {
	fanout [256]uint32
	count  int64
	large  int64 // entries in the table of 64-bit offsets
	f      oid.Format
	n      int64 // an id's length
}

// loadIdxHead reads and checks an index of object format f's header and
// trailer: it must be size bytes long and name the pack whose checksum is
// given.
func loadIdxHead(r *objectReader, checksum string, f oid.Format) (*idxHead, error) {
	n := int64(f.Size())
	if n == 0 {
		return nil, fmt.Errorf("index of unknown object format %v", f)
	}
	trailer := 2 * n
	if r.size < idxHeaderLen+trailer {
		return nil, fmt.Errorf("index of %d bytes is too short", r.size)
	}
	head, err := r.view(0, idxHeaderLen)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(head[:8], idxMagic) {
		return nil, errors.New("not a version 2 pack index")
	}
	h := &idxHead{f: f, n: n}
	for i := range h.fanout {
		h.fanout[i] = binary.BigEndian.Uint32(head[8+4*i:])
		if i > 0 && h.fanout[i] < h.fanout[i-1] {
			return nil, errors.New("index fanout is not sorted")
		}
	}
	h.count = int64(h.fanout[255])
	rest := r.size - idxHeaderLen - trailer - (n+8)*h.count
	if rest < 0 || rest%8 != 0 {
		return nil, fmt.Errorf("index of %d bytes cannot hold %d entries", r.size, h.count)
	}
	h.large = rest / 8
	sum, err := r.view(r.size-trailer, n)
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", sum) != checksum {
		return nil, fmt.Errorf("index names pack %x, not %s", sum, checksum)
	}
	return h, nil
}

// packIndex is a pack index read in place.
type packIndex struct {
	*idxHead
	r *objectReader
}

// find returns the position of id in the index, if it is there.
//
// Ids are hashes, spread evenly, so it first reads the block where h would
// lie if they were spread exactly so, and searches within that block when
// its first and last ids bracket h, as they almost always do. On object
// storage that is one round trip for a lookup in a large index, not one
// for each level of a binary search over the blocks of h's fanout bucket
// (at ten million objects a bucket spans a dozen blocks, and a
// fetch's lookups of the trees its client has were most of its reads).
func (x *packIndex) find(id oid.ID) (int64, bool, error) {
	if id.Format() != x.f {
		return 0, false, nil // an id of another format names nothing here
	}
	h := id.Raw()
	n := x.n
	lo := int64(0)
	if h[0] > 0 {
		lo = int64(x.fanout[h[0]-1])
	}
	hi := int64(x.fanout[h[0]])
	if hi-lo > x.r.bs/n { // the bucket spans more than one block
		// Where h falls in its bucket, by its next eight bytes.
		frac := float64(binary.BigEndian.Uint64(h[1:9])) / (1 << 64)
		guess := min(lo+int64(frac*float64(hi-lo)), hi-1)
		// The ids wholly within the guess's block, and within the bucket.
		b := (idxHeaderLen + n*guess) / x.r.bs
		first := max(lo, (b*x.r.bs-idxHeaderLen+n-1)/n)
		last := min(hi-1, ((b+1)*x.r.bs-idxHeaderLen-n)/n)
		if first < last {
			fname, err := x.r.view(idxHeaderLen+n*first, n)
			if err != nil {
				return 0, false, err
			}
			lname, err := x.r.view(idxHeaderLen+n*last, n)
			if err != nil {
				return 0, false, err
			}
			switch {
			case bytes.Compare(h[:], fname) < 0:
				hi = first
			case bytes.Compare(h[:], lname) > 0:
				lo = last + 1
			default:
				lo, hi = first, last+1
			}
		}
	}
	for lo < hi {
		mid := int64(uint64(lo+hi) >> 1)
		name, err := x.r.view(idxHeaderLen+n*mid, n)
		if err != nil {
			return 0, false, err
		}
		switch c := bytes.Compare(name, h[:]); {
		case c == 0:
			return mid, true, nil
		case c < 0:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return 0, false, nil
}

// offset returns the pack offset of the entry at position pos.
func (x *packIndex) offset(pos int64) (int64, error) {
	b, err := x.r.view(idxHeaderLen+(x.n+4)*x.count+4*pos, 4)
	if err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint32(b)
	if v&0x80000000 == 0 {
		return int64(v), nil
	}
	i := int64(v &^ 0x80000000)
	if i >= x.large {
		return 0, fmt.Errorf("index entry %d names 64-bit offset %d of %d", pos, i, x.large)
	}
	if b, err = x.r.view(idxHeaderLen+(x.n+8)*x.count+8*i, 8); err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(b)), nil
}

// findOffset returns the pack offset of id, if the pack holds it.
func (x *packIndex) findOffset(h oid.ID) (int64, bool, error) {
	pos, ok, err := x.find(h)
	if !ok || err != nil {
		return 0, false, err
	}
	off, err := x.offset(pos)
	return off, err == nil, err
}

// eachID calls fn with every id in the index, in order, reading them in one
// stream rather than through the cache.
func (x *packIndex) eachID(fn func(oid.ID) error) error {
	rc, err := x.r.stream(idxHeaderLen, x.n*x.count)
	if err != nil {
		return err
	}
	defer rc.Close()
	br := bufio.NewReaderSize(rc, 64<<10)
	b := make([]byte, x.n)
	for range x.count {
		if _, err := io.ReadFull(br, b); err != nil {
			return &StoreError{fmt.Errorf("reading %s: %w", x.r.key, err)}
		}
		if err := fn(oid.MustFromBytes(x.f, b)); err != nil {
			return err
		}
	}
	return nil
}

// A pack's entry list is its entries in pack order, each with its CRC and
// id: what Git computes with a reverse index (.rev) and the pack index
// together, in one table read in sequence. After a header naming the pack
// (header.go), fixed records:
//
//	offset uint64 | crc uint32 | id
//
// where the id is the object format's length. It ends each entry (an entry ends where the next begins) and gives its
// CRC, for pack reuse, without a table of offsets in memory; and a full
// clone reads it straight through.

// entryLen is the length of an entry list's records in format f.
func entryLen(f oid.Format) int { return 12 + f.Size() }

// entryHeaderLen is the length of an entry list's header in format f.
func entryHeaderLen(f oid.Format) int { return headerLen(f) }

const entryVersion = 1

var entryMagic = []byte("HENT")

// packEntryRecord is one record of an entry list.
type packEntryRecord struct {
	offset int64
	crc    uint32
	hash   oid.ID
}

// put writes the record into b, which is a record's length.
func (e *packEntryRecord) put(b []byte) {
	binary.BigEndian.PutUint64(b, uint64(e.offset))
	binary.BigEndian.PutUint32(b[8:], e.crc)
	if e.hash.Format() != 0 {
		copy(b[12:], e.hash.Raw())
	} else {
		clear(b[12:]) // a delta's first-pass record: no id yet
	}
}

// get reads a record of format f from b.
func (e *packEntryRecord) get(b []byte, f oid.Format) {
	e.offset = int64(binary.BigEndian.Uint64(b))
	e.crc = binary.BigEndian.Uint32(b[8:])
	e.hash = oid.MustFromBytes(f, b[12:12+f.Size()])
}

// entryListWriter writes an entry list: the header, then each record as
// it is added, in pack order.
type entryListWriter struct {
	w    *bufio.Writer
	last int64
	rec  []byte
}

// newEntryListWriter starts the entry list of a pack of count entries
// whose checksum (of the pack's format) is given.
func newEntryListWriter(w io.Writer, count int64, checksum oid.ID) (*entryListWriter, error) {
	f := checksum.Format()
	bw := bufio.NewWriterSize(w, 64<<10)
	_, err := bw.Write(putHeader(entryMagic, entryVersion, count, checksum))
	return &entryListWriter{w: bw, last: -1, rec: make([]byte, entryLen(f))}, err
}

func (w *entryListWriter) add(e packEntryRecord) error {
	if e.offset <= w.last {
		return fmt.Errorf("entry list out of order: %d after %d", e.offset, w.last)
	}
	w.last = e.offset
	e.put(w.rec)
	_, err := w.w.Write(w.rec)
	return err
}

func (w *entryListWriter) flush() error { return w.w.Flush() }

// entryListSize is the length of an entry list of count entries in format
// f.
func entryListSize(count int64, f oid.Format) int64 {
	return int64(entryHeaderLen(f)) + int64(entryLen(f))*count
}

// entryList is a pack's entry list read in place.
type entryList struct {
	r        *objectReader
	count    int64
	packSize int64
	f        oid.Format
}

// loadEntryCount reads and checks an entry list of format f's header: it
// must be size bytes long and name the pack whose checksum is given. It
// returns the number of entries.
func loadEntryCount(r *objectReader, checksum string, f oid.Format) (int64, error) {
	if f.Size() == 0 {
		return 0, fmt.Errorf("entry list of unknown object format %v", f)
	}
	head, err := r.view(0, int64(entryHeaderLen(f)))
	if err != nil {
		return 0, err
	}
	count, err := parseHeader(head, entryMagic, entryVersion, checksum, f)
	if err != nil {
		return 0, err
	}
	if entryListSize(count, f) != r.size {
		return 0, fmt.Errorf("entry list of %d bytes cannot hold %d entries", r.size, count)
	}
	return count, nil
}

// at returns record i.
func (l *entryList) at(i int64) (packEntryRecord, error) {
	var e packEntryRecord
	n := int64(entryLen(l.f))
	b, err := l.r.view(int64(entryHeaderLen(l.f))+n*i, n)
	if err != nil {
		return e, err
	}
	e.get(b, l.f)
	return e, nil
}

// entry returns the entry at a pack offset: its CRC and where it ends (at
// the next entry, or at the pack's trailing checksum).
func (l *entryList) entry(off int64) (crc uint32, end int64, err error) {
	lo, hi := int64(0), l.count
	for lo < hi {
		mid := int64(uint64(lo+hi) >> 1)
		e, err := l.at(mid)
		if err != nil {
			return 0, 0, err
		}
		switch {
		case e.offset == off:
			end = l.packSize - int64(l.f.Size())
			if mid+1 < l.count {
				next, err := l.at(mid + 1)
				if err != nil {
					return 0, 0, err
				}
				end = next.offset
			}
			if end <= off {
				return 0, 0, fmt.Errorf("entry list out of order at %d", off)
			}
			return e.crc, end, nil
		case e.offset < off:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return 0, 0, fmt.Errorf("no entry at offset %d", off)
}

// each calls fn with every entry in pack order, and where it ends, reading
// the list in one stream rather than through the cache.
func (l *entryList) each(fn func(e packEntryRecord, end int64) error) error {
	rc, err := l.r.stream(int64(entryHeaderLen(l.f)), int64(entryLen(l.f))*l.count)
	if err != nil {
		return err
	}
	defer rc.Close()
	br := bufio.NewReaderSize(rc, 64<<10)
	b := make([]byte, entryLen(l.f))
	read := func() (packEntryRecord, error) {
		var e packEntryRecord
		if _, err := io.ReadFull(br, b); err != nil {
			return e, &StoreError{fmt.Errorf("reading %s: %w", l.r.key, err)}
		}
		e.get(b, l.f)
		return e, nil
	}
	if l.count == 0 {
		return nil
	}
	cur, err := read()
	if err != nil {
		return err
	}
	for i := int64(1); i <= l.count; i++ {
		var next packEntryRecord
		end := l.packSize - int64(l.f.Size())
		if i < l.count {
			if next, err = read(); err != nil {
				return err
			}
			end = next.offset
		}
		if end <= cur.offset {
			return fmt.Errorf("entry list out of order at %d", cur.offset)
		}
		if err := fn(cur, end); err != nil {
			return err
		}
		cur = next
	}
	return nil
}
