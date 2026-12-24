// Package oid is Git's object ids in either of its two formats, SHA-1 and
// SHA-256, as one comparable value: usable as a map key, compared with ==,
// and carrying its format, so that it prints and encodes itself without
// being told which it is. A repository has one format; ids of the other
// never meet its own.
package oid

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"

	"github.com/pjbgf/sha1cd"
)

// Format is an object format: the hash that names a repository's objects.
type Format uint8

const (
	// SHA1 is Git's original format, hashed with collision detection as
	// Git hashes it (sha1cd, after Git's sha1dc).
	SHA1 Format = 1
	// SHA256 is Git's newer format.
	SHA256 Format = 2
)

// MaxSize is the largest id, in bytes.
const MaxSize = 32

// Size returns the length of the format's ids in bytes: 20 or 32.
func (f Format) Size() int {
	switch f {
	case SHA1:
		return 20
	case SHA256:
		return 32
	}
	return 0
}

// HexSize returns the length of the format's ids in hexadecimal.
func (f Format) HexSize() int { return 2 * f.Size() }

// Valid reports whether f is a known format.
func (f Format) Valid() bool { return f == SHA1 || f == SHA256 }

// String returns the name Git gives the format: "sha1" or "sha256", as in
// the object-format capability and extensions.objectFormat.
func (f Format) String() string {
	switch f {
	case SHA1:
		return "sha1"
	case SHA256:
		return "sha256"
	}
	return "unknown(" + strconv.Itoa(int(f)) + ")"
}

// ParseFormat returns the format Git names name ("sha1" or "sha256").
func ParseFormat(name string) (Format, error) {
	switch name {
	case "sha1":
		return SHA1, nil
	case "sha256":
		return SHA256, nil
	}
	return 0, fmt.Errorf("unknown object format %q (Git's are sha1 and sha256)", name)
}

// New returns a hash of the format, for object ids and for pack and index
// checksums alike.
func (f Format) New() hash.Hash {
	switch f {
	case SHA1:
		return sha1cd.New()
	case SHA256:
		return sha256.New()
	}
	panic("oid: hash of unknown format " + f.String())
}

// Zero returns the format's all-zero id, which Git sends for a ref that
// does not exist (a push creating or deleting one).
func (f Format) Zero() ID { return ID{f: f} }

// ID is one object id. The zero ID has no format: it stands for "none".
type ID struct {
	b [MaxSize]byte
	f Format
}

// Format returns the id's format, or 0 for the zero ID.
func (id ID) Format() Format { return id.f }

// IsZero reports whether id names no object: the zero ID, or a format's
// all-zero id.
func (id ID) IsZero() bool { return id.b == [MaxSize]byte{} }

// Bytes returns the id's bytes, a copy: 20 or 32 of them.
func (id ID) Bytes() []byte { return bytes.Clone(id.b[:id.f.Size()]) }

// Raw returns the id's bytes without copying. The caller must not change
// them.
func (id *ID) Raw() []byte { return id.b[:id.f.Size()] }

// Byte returns the id's byte i.
func (id ID) Byte(i int) byte { return id.b[i] }

// String returns the id in lowercase hexadecimal, as Git writes it; the
// zero ID is the empty string.
func (id ID) String() string { return hex.EncodeToString(id.b[:id.f.Size()]) }

// Compare orders ids of one format as Git does, by their bytes.
func (id ID) Compare(o ID) int { return bytes.Compare(id.b[:], o.b[:]) }

// FromBytes returns the id of format f whose bytes are b, which must be
// exactly f.Size() long.
func FromBytes(f Format, b []byte) (ID, error) {
	if !f.Valid() {
		return ID{}, fmt.Errorf("unknown object format %v", f)
	}
	if len(b) != f.Size() {
		return ID{}, fmt.Errorf("%s object id of %d bytes, not %d", f, len(b), f.Size())
	}
	id := ID{f: f}
	copy(id.b[:], b)
	return id, nil
}

// MustFromBytes is FromBytes for bytes known to be the right length (read
// at a fixed size from a format the caller checked).
func MustFromBytes(f Format, b []byte) ID {
	id, err := FromBytes(f, b)
	if err != nil {
		panic(err)
	}
	return id
}

// ErrInvalid is returned for text that is not an object id.
var ErrInvalid = errors.New("not an object id")

// Parse returns the id of format f written as s, in hexadecimal of either
// case, exactly f.HexSize() digits long.
func Parse(f Format, s string) (ID, error) {
	if !f.Valid() {
		return ID{}, fmt.Errorf("unknown object format %v", f)
	}
	if len(s) != f.HexSize() {
		return ID{}, fmt.Errorf("%w: %q is %d digits, a %s id %d", ErrInvalid, s, len(s), f, f.HexSize())
	}
	id := ID{f: f}
	if _, err := hex.Decode(id.b[:], []byte(s)); err != nil {
		return ID{}, fmt.Errorf("%w: %q: %v", ErrInvalid, s, err)
	}
	return id, nil
}

// ParseAny returns the id written as s in whichever format its length
// says: 40 digits SHA-1, 64 SHA-256.
func ParseAny(s string) (ID, error) {
	switch len(s) {
	case SHA1.HexSize():
		return Parse(SHA1, s)
	case SHA256.HexSize():
		return Parse(SHA256, s)
	}
	return ID{}, fmt.Errorf("%w: %q is %d digits, not 40 (sha1) or 64 (sha256)", ErrInvalid, s, len(s))
}

// MustParse is Parse that panics, for ids written in code and tests.
func MustParse(f Format, s string) ID {
	id, err := Parse(f, s)
	if err != nil {
		panic(err)
	}
	return id
}

// MustParseAny is ParseAny that panics, for ids from tests' own Git
// repositories.
func MustParseAny(s string) ID {
	id, err := ParseAny(s)
	if err != nil {
		panic(err)
	}
	return id
}

// Hasher computes an object's id: the hash of Git's header ("<type>
// <size>\x00") and the content.
type Hasher struct {
	hash.Hash
	f Format
}

// NewHasher returns a hasher for an object of format f, of the type Git
// names typ ("commit", "tree", "blob", "tag"), size bytes long.
func NewHasher(f Format, typ string, size int64) Hasher {
	h := Hasher{f.New(), f}
	h.Write([]byte(typ))
	h.Write([]byte{' '})
	h.Write(strconv.AppendInt(nil, size, 10))
	h.Write([]byte{0})
	return h
}

// ID returns the id of what was written.
func (h Hasher) ID() ID {
	id := ID{f: h.f}
	h.Hash.Sum(id.b[:0])
	return id
}

// Compute returns the id of an object of format f, type typ and the given
// content.
func Compute(f Format, typ string, content []byte) ID {
	h := NewHasher(f, typ, int64(len(content)))
	h.Write(content)
	return h.ID()
}

// Sum returns the id-sized hash of format f over data, as a pack's or an
// index's checksum is.
func Sum(f Format, data []byte) ID {
	h := f.New()
	h.Write(data)
	id := ID{f: f}
	h.Sum(id.b[:0])
	return id
}

// FromHash returns what h, a hash of format f, has summed so far, as an id
// (a pack's or an index's checksum).
func FromHash(f Format, h hash.Hash) ID {
	id := ID{f: f}
	h.Sum(id.b[:0])
	return id
}
