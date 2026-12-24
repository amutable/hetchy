package repo

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/amutable/hetchy/internal/oid"
)

// The files Hetchy keeps beside a pack in formats of its own, the entry list
// and the commit graph, start with the same header:
//
//	magic (4 bytes) | version uint16 | object format uint16 | count uint64 | pack checksum
//
// all big-endian. The version is the file's own; the object format, 1 for
// SHA-1 and 2 for SHA-256 as Git numbers them, gives the length of the
// checksum and of every id after it. So each file says how to read it
// without its pack's descriptor. A change to either raises both its version
// and the descriptor's format, which an older server checks first
// (docs/ARCHITECTURE.md, Format versions).

func headerLen(f oid.Format) int { return 4 + 2 + 2 + 8 + f.Size() }

// maxHeaderCount is the largest count a header may claim, far above any
// pack's (32 bits), so that lengths computed from one cannot overflow.
const maxHeaderCount = 1 << 40

func putHeader(magic []byte, version uint16, count int64, checksum oid.ID) []byte {
	f := checksum.Format()
	b := make([]byte, headerLen(f))
	copy(b, magic)
	binary.BigEndian.PutUint16(b[4:], version)
	binary.BigEndian.PutUint16(b[6:], uint16(f))
	binary.BigEndian.PutUint64(b[8:], uint64(count))
	copy(b[16:], checksum.Raw())
	return b
}

// parseHeader checks that b, at least headerLen(f) bytes, starts with the
// header of a file of the kind magic names, in the version and object format
// given, of the pack whose checksum is given in hex. It returns the count.
func parseHeader(b, magic []byte, version uint16, checksum string, f oid.Format) (int64, error) {
	if !bytes.Equal(b[:4], magic) {
		return 0, fmt.Errorf("it starts with %q, not %q", b[:4], magic)
	}
	if v := binary.BigEndian.Uint16(b[4:]); v != version {
		return 0, fmt.Errorf("its version is %d, not %d", v, version)
	}
	if g := binary.BigEndian.Uint16(b[6:]); g != uint16(f) {
		return 0, fmt.Errorf("its object format is %d, not %d (%s)", g, uint16(f), f)
	}
	count := binary.BigEndian.Uint64(b[8:])
	if count > maxHeaderCount {
		return 0, fmt.Errorf("it claims %d records", count)
	}
	if sum := fmt.Sprintf("%x", b[16:headerLen(f)]); sum != checksum {
		return 0, fmt.Errorf("it names pack %s, not %s", sum, checksum)
	}
	return int64(count), nil
}
