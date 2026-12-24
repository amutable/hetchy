package repo

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/oid"
)

// packScanner reads a pack forward once, in either object format: its
// header, each entry's header and data, and its trailing checksum, which
// it checks. It tracks offsets exactly (zlib is given a byte reader, so
// it reads no further than each stream), each entry's CRC-32 over its
// stored bytes, as an index records it, and the pack's checksum over all
// it reads.
type packScanner struct {
	f   oid.Format
	br  *bufio.Reader
	off int64
	sum hash.Hash   // the pack's checksum so far
	crc hash.Hash32 // the current entry's CRC
	z   io.ReadCloser
}

func newPackScanner(r io.Reader, f oid.Format) *packScanner {
	return &packScanner{f: f, br: bufio.NewReaderSize(r, 64<<10), sum: f.New(), crc: crc32.NewIEEE()}
}

// ReadByte and Read count, CRC and hash what they read.
func (s *packScanner) ReadByte() (byte, error) {
	c, err := s.br.ReadByte()
	if err == nil {
		s.off++
		b := [1]byte{c}
		s.sum.Write(b[:])
		s.crc.Write(b[:])
	}
	return c, err
}

func (s *packScanner) Read(p []byte) (int, error) {
	n, err := s.br.Read(p)
	s.off += int64(n)
	s.sum.Write(p[:n])
	s.crc.Write(p[:n])
	return n, err
}

// header reads the pack's header and returns its object count.
func (s *packScanner) header() (uint32, error) {
	var h [12]byte
	if _, err := io.ReadFull(s, h[:]); err != nil {
		return 0, fmt.Errorf("pack header: %w", unexpected(err))
	}
	if string(h[:4]) != "PACK" {
		return 0, errors.New("not a pack: no PACK signature")
	}
	if v := binary.BigEndian.Uint32(h[4:]); v != 2 && v != 3 {
		return 0, fmt.Errorf("pack version %d is not supported", v)
	}
	return binary.BigEndian.Uint32(h[8:]), nil
}

// scannedHeader is an entry's header as the scanner read it.
type scannedHeader struct {
	offset int64
	typ    plumbing.ObjectType
	size   int64  // the inflated data's size (a delta's, for deltas)
	base   int64  // an offset delta's base offset
	ref    oid.ID // a reference delta's base
}

// next reads the next entry's header, starting its CRC.
func (s *packScanner) next() (*scannedHeader, error) {
	s.crc.Reset()
	h := &scannedHeader{offset: s.off}
	c, err := s.ReadByte()
	if err != nil {
		return nil, fmt.Errorf("entry at %d: %w", h.offset, unexpected(err))
	}
	h.typ = plumbing.ObjectType((c >> 4) & 7)
	h.size = int64(c & 0x0f)
	for shift := 4; c&0x80 != 0; shift += 7 {
		if shift > 56 {
			return nil, fmt.Errorf("entry at %d: size overflows", h.offset)
		}
		if c, err = s.ReadByte(); err != nil {
			return nil, fmt.Errorf("entry at %d: %w", h.offset, unexpected(err))
		}
		h.size |= int64(c&0x7f) << shift
	}
	switch h.typ {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
	case plumbing.OFSDeltaObject:
		c, err := s.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("entry at %d: %w", h.offset, unexpected(err))
		}
		rel := int64(c & 0x7f)
		for c&0x80 != 0 {
			if rel > 1<<55 {
				return nil, fmt.Errorf("entry at %d: delta offset overflows", h.offset)
			}
			if c, err = s.ReadByte(); err != nil {
				return nil, fmt.Errorf("entry at %d: %w", h.offset, unexpected(err))
			}
			rel = (rel+1)<<7 | int64(c&0x7f)
		}
		h.base = h.offset - rel
	case plumbing.REFDeltaObject:
		b := make([]byte, s.f.Size())
		if _, err := io.ReadFull(s, b); err != nil {
			return nil, fmt.Errorf("entry at %d: %w", h.offset, unexpected(err))
		}
		h.ref = oid.MustFromBytes(s.f, b)
	default:
		return nil, fmt.Errorf("object at %d: invalid type %d", h.offset, h.typ)
	}
	return h, nil
}

// data inflates the current entry's data into w, which must come to
// exactly size bytes, and returns the entry's CRC.
func (s *packScanner) data(w io.Writer, size int64) (uint32, error) {
	var err error
	if s.z == nil {
		s.z, err = zlib.NewReader(s)
	} else {
		err = s.z.(zlib.Resetter).Reset(s, nil)
	}
	if err != nil {
		return 0, unexpected(err)
	}
	// One byte past the size, to catch data longer than its header says.
	n, err := io.Copy(w, io.LimitReader(s.z, size+1))
	if err != nil {
		return 0, unexpected(err)
	}
	if n != size {
		return 0, fmt.Errorf("data of %d bytes where its header says %d", n, size)
	}
	// Read the stream to its end, so its checksum is checked and the next
	// entry starts where it should.
	var one [1]byte
	if m, err := s.z.Read(one[:]); m != 0 || err != io.EOF {
		if err == nil || err == io.EOF {
			return 0, fmt.Errorf("data longer than its header's %d bytes", size)
		}
		return 0, unexpected(err)
	}
	return s.crc.Sum32(), nil
}

// checksum reads the pack's trailing checksum and checks it against what
// was read.
func (s *packScanner) checksum() (oid.ID, error) {
	want := oid.FromHash(s.f, s.sum)
	b := make([]byte, s.f.Size())
	if _, err := io.ReadFull(s.br, b); err != nil {
		return oid.ID{}, fmt.Errorf("pack checksum: %w", unexpected(err))
	}
	got := oid.MustFromBytes(s.f, b)
	if got != want {
		return oid.ID{}, fmt.Errorf("pack checksum is %s, but its contents hash to %s", got, want)
	}
	return got, nil
}

// unexpected turns an end of input in the middle of a pack into
// io.ErrUnexpectedEOF.
func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
