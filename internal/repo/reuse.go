package repo

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"slices"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/oid"
)

// Pack reuse: a fetch's pack is written from the entries already stored,
// still compressed, copied from the chunks as they are, rather than
// decoding every object and encoding a new pack (with fresh deltas) as
// go-git's encoder does. Like Git's own pack reuse:
//
//   - a whole object is copied verbatim;
//   - an offset delta whose base is also sent is copied with only its base
//     offset rewritten (the base is earlier in the new pack too, since
//     entries keep their stored order);
//   - a reference delta whose base is also sent is copied verbatim;
//   - any other delta (its base is one the client has) is sent as the whole
//     object, decoded and compressed again.
//
// Every copied entry is checked against the CRC its pack's index records,
// so stored corruption is caught rather than sent. Memory is bounded by the
// number of objects sent, not their size.

// reuseItem is one object to send and where it is stored.
type reuseItem struct {
	hash oid.ID
	pack int   // position of its pack among the snapshot's
	off  int64 // its entry's offset in that pack
}

// WritePlan writes the plan's objects as a pack.
func (s *Snapshot) WritePlan(w io.Writer, plan *FetchPlan) error {
	if plan.All {
		prog := plan.Progress
		if prog == nil {
			prog = func(string, int64, int64) {}
		}
		return s.writeAll(w, prog)
	}
	items := make([]reuseItem, 0, len(plan.Objects))
	sending := make(map[oid.ID]bool, len(plan.Objects))
	for _, h := range plan.Objects {
		if sending[h] {
			continue
		}
		p, i, off, err := s.Storer.locate(h)
		if err != nil {
			return fmt.Errorf("object %s: %w", h, err)
		}
		if p == nil {
			return fmt.Errorf("object %s: %w", h, ErrObjectNotFound)
		}
		sending[h] = true
		items = append(items, reuseItem{h, i, off})
	}
	s.Storer.mu.RLock()
	packs := slices.Clone(s.Storer.packs)
	s.Storer.mu.RUnlock()

	// Stored order within each pack, so an offset delta's base (always
	// earlier in its pack) is written before it.
	slices.SortFunc(items, func(a, b reuseItem) int {
		return cmp.Or(cmp.Compare(a.pack, b.pack), cmp.Compare(a.off, b.off))
	})
	type packOff struct {
		pack int
		off  int64
	}
	at := make(map[packOff]int64, len(items)) // where each entry goes in the new pack

	bw := bufio.NewWriterSize(w, 64<<10)
	sum := s.Format.New()
	out := &countWriter{w: io.MultiWriter(bw, sum)}
	var head [12]byte
	copy(head[:], "PACK")
	binary.BigEndian.PutUint32(head[4:], 2)
	binary.BigEndian.PutUint32(head[8:], uint32(len(items)))
	if _, err := out.Write(head[:]); err != nil {
		return err
	}
	for _, it := range items {
		at[packOff{it.pack, it.off}] = out.n
		p := packs[it.pack]
		crc, end, err := p.entries.entry(it.off)
		if err != nil {
			return fmt.Errorf("object %s: %w", it.hash, err)
		}
		e, err := readEntryHeader(p.raw, it.off, end, s.Format)
		if err != nil {
			return fmt.Errorf("object %s: %w", it.hash, err)
		}
		switch {
		case !e.typ.IsDelta():
			err = copyEntry(out, p, it.off, e, nil, crc)
		case e.typ == plumbing.OFSDeltaObject:
			if base, ok := at[packOff{it.pack, e.base}]; ok {
				err = copyEntry(out, p, it.off, e, ofsHeader(e.size, out.n-base), crc)
			} else {
				err = s.writeWhole(out, it.hash)
			}
		case sending[e.ref]:
			err = copyEntry(out, p, it.off, e, nil, crc)
		default:
			err = s.writeWhole(out, it.hash)
		}
		if err != nil {
			return fmt.Errorf("object %s: %w", it.hash, err)
		}
	}
	if _, err := bw.Write(sum.Sum(nil)); err != nil {
		return err
	}
	return bw.Flush()
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// entryHeader is a stored entry's header.
type entryHeader struct {
	typ  plumbing.ObjectType
	size int64 // the inflated data's size (for a delta, the delta's)
	// hdr is the header's length in the pack: data starts after it.
	hdr int64
	// base is an offset delta's base offset; ref a reference delta's base.
	base int64
	ref  oid.ID
	end  int64 // where the entry ends
}

// readEntryHeader reads the header of the entry at off of the pack r, of
// object format f, which ends at or before end.
func readEntryHeader(r io.ReaderAt, off, end int64, f oid.Format) (*entryHeader, error) {
	if end <= off {
		return nil, fmt.Errorf("no entry at %d", off)
	}
	b := make([]byte, min(end-off, 64))
	if n, err := r.ReadAt(b, off); n < len(b) {
		return nil, fmt.Errorf("reading entry at %d: %w", off, cmp.Or(err, io.ErrUnexpectedEOF))
	}
	e := &entryHeader{end: end}
	i := 0
	next := func() (byte, error) {
		if i >= len(b) {
			return 0, errors.New("entry header too long")
		}
		i++
		return b[i-1], nil
	}
	c, err := next()
	if err != nil {
		return nil, err
	}
	e.typ = plumbing.ObjectType((c >> 4) & 7)
	e.size = int64(c & 0x0f)
	for shift := 4; c&0x80 != 0; shift += 7 {
		if c, err = next(); err != nil || shift > 56 {
			return nil, cmp.Or(err, errors.New("entry size overflows"))
		}
		e.size |= int64(c&0x7f) << shift
	}
	switch e.typ {
	case plumbing.OFSDeltaObject:
		c, err := next()
		if err != nil {
			return nil, err
		}
		rel := int64(c & 0x7f)
		for c&0x80 != 0 {
			if c, err = next(); err != nil || rel > 1<<55 {
				return nil, cmp.Or(err, errors.New("delta offset overflows"))
			}
			rel = (rel+1)<<7 | int64(c&0x7f)
		}
		if rel <= 0 || rel > off {
			return nil, fmt.Errorf("entry at %d: bad base offset", off)
		}
		e.base = off - rel
	case plumbing.REFDeltaObject:
		n := f.Size()
		if i+n > len(b) {
			return nil, errors.New("entry header too long")
		}
		e.ref = oid.MustFromBytes(f, b[i:i+n])
		i += n
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
	default:
		return nil, fmt.Errorf("entry at %d: invalid type %d", off, e.typ)
	}
	e.hdr = int64(i)
	return e, nil
}

// copyEntry copies the stored entry at off to out, with its header replaced
// by hdr if hdr is not nil, and checks the stored bytes against want, the
// CRC its pack's index records.
func copyEntry(out io.Writer, p *readPack, off int64, e *entryHeader, hdr []byte, want uint32) error {
	crc := crc32.NewIEEE()
	src := io.NewSectionReader(p.raw, off, e.end-off)
	if hdr != nil {
		orig := make([]byte, e.hdr)
		if _, err := io.ReadFull(src, orig); err != nil {
			return err
		}
		crc.Write(orig)
		if _, err := out.Write(hdr); err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.MultiWriter(out, crc), src); err != nil {
		return err
	}
	if crc.Sum32() != want {
		return fmt.Errorf("stored entry at %d is corrupt (CRC %08x, index says %08x)", off, crc.Sum32(), want)
	}
	return nil
}

// ofsHeader encodes an offset delta's header: its type and delta size, and
// the distance back to its base.
func ofsHeader(size, rel int64) []byte {
	h := typeSize(plumbing.OFSDeltaObject, size)
	o := []byte{byte(rel & 0x7f)}
	for rel >>= 7; rel > 0; rel >>= 7 {
		rel--
		o = append([]byte{byte(0x80 | rel&0x7f)}, o...)
	}
	return append(h, o...)
}

// typeSize encodes an entry's type and size.
func typeSize(t plumbing.ObjectType, size int64) []byte {
	c := byte(t)<<4 | byte(size&0x0f)
	size >>= 4
	var h []byte
	for size > 0 {
		h = append(h, c|0x80)
		c = byte(size & 0x7f)
		size >>= 7
	}
	return append(h, c)
}

// writeWhole writes an object as a whole entry, decoded and compressed
// again.
func (s *Snapshot) writeWhole(out io.Writer, h oid.ID) error {
	typ, data, err := s.Storer.object(h)
	if err != nil {
		return err
	}
	if _, err := out.Write(typeSize(typ, int64(len(data)))); err != nil {
		return err
	}
	z := zlib.NewWriter(out)
	if _, err := io.Copy(z, bytes.NewReader(data)); err != nil {
		return err
	}
	return z.Close()
}
