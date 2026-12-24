package oid

import (
	"errors"
	"strings"
	"testing"
)

// The empty blob's id in each format, as Git computes it.
const (
	emptyBlobSHA1   = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	emptyBlobSHA256 = "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813"
)

func TestCompute(t *testing.T) {
	for _, c := range []struct {
		f    Format
		want string
	}{{SHA1, emptyBlobSHA1}, {SHA256, emptyBlobSHA256}} {
		id := Compute(c.f, "blob", nil)
		if id.String() != c.want {
			t.Errorf("%s empty blob = %s, want %s", c.f, id, c.want)
		}
		if id.Format() != c.f || len(id.Bytes()) != c.f.Size() || len(id.String()) != c.f.HexSize() {
			t.Errorf("%s: format %v, %d bytes, %d digits", c.f, id.Format(), len(id.Bytes()), len(id.String()))
		}
	}
	// Hashing as a stream gives the same id.
	h := NewHasher(SHA256, "blob", 5)
	h.Write([]byte("he"))
	h.Write([]byte("llo"))
	if got, want := h.ID(), Compute(SHA256, "blob", []byte("hello")); got != want {
		t.Errorf("streamed %s, whole %s", got, want)
	}
}

// SHA-1 ids are hashed with collision detection, as Git's are: the two
// PDFs of the SHAttered attack hash differently, where plain SHA-1 gives
// them the same hash. sha1cd's own tests cover the detection; this checks
// that SHA-1 ids go through it.
func TestSHA1IsCollisionDetecting(t *testing.T) {
	if _, ok := SHA1.New().(interface{ CollisionResistantSum([]byte) ([]byte, bool) }); !ok {
		t.Fatal("SHA-1 ids are not hashed with sha1cd")
	}
}

func TestParse(t *testing.T) {
	a := MustParse(SHA1, emptyBlobSHA1)
	if b, err := ParseAny(strings.ToUpper(emptyBlobSHA1)); err != nil || b != a {
		t.Errorf("ParseAny upper case: %v, %v", b, err)
	}
	c, err := ParseAny(emptyBlobSHA256)
	if err != nil || c.Format() != SHA256 || c.String() != emptyBlobSHA256 {
		t.Errorf("ParseAny sha256: %v, %v", c, err)
	}
	for _, bad := range []struct {
		f Format
		s string
	}{
		{SHA1, emptyBlobSHA256},         // the other format's length
		{SHA256, emptyBlobSHA1},         // likewise
		{SHA1, emptyBlobSHA1[:39]},      // short
		{SHA1, "g" + emptyBlobSHA1[1:]}, // not hex
		{0, emptyBlobSHA1},              // no format
	} {
		if _, err := Parse(bad.f, bad.s); err == nil {
			t.Errorf("Parse(%v, %q) accepted", bad.f, bad.s)
		}
	}
	if _, err := ParseAny("abc"); !errors.Is(err, ErrInvalid) {
		t.Errorf("ParseAny(abc) = %v, want ErrInvalid", err)
	}
}

func TestZero(t *testing.T) {
	var none ID
	if !none.IsZero() || none.String() != "" || none.Format() != 0 {
		t.Errorf("zero ID: %v %q %v", none.IsZero(), none, none.Format())
	}
	for _, f := range []Format{SHA1, SHA256} {
		z := f.Zero()
		if !z.IsZero() || z.String() != strings.Repeat("0", f.HexSize()) {
			t.Errorf("%s zero = %q", f, z)
		}
		if p, err := Parse(f, strings.Repeat("0", f.HexSize())); err != nil || p != z {
			t.Errorf("%s parsed zero = %v, %v", f, p, err)
		}
	}
}

func TestComparableAcrossFormats(t *testing.T) {
	// The same leading bytes in two formats are two ids.
	a := MustFromBytes(SHA1, make([]byte, 20))
	b := MustFromBytes(SHA256, make([]byte, 32))
	if a == b {
		t.Error("ids of two formats compare equal")
	}
	m := map[ID]bool{a: true}
	if m[b] {
		t.Error("ids of two formats share a map key")
	}
	if _, err := FromBytes(SHA256, make([]byte, 20)); err == nil {
		t.Error("FromBytes accepted 20 bytes for sha256")
	}
}

func TestCompareOrdersByBytes(t *testing.T) {
	lo := MustParse(SHA256, "00"+strings.Repeat("f", 62))
	hi := MustParse(SHA256, "01"+strings.Repeat("0", 62))
	if lo.Compare(hi) >= 0 || hi.Compare(lo) <= 0 || lo.Compare(lo) != 0 {
		t.Error("Compare does not order by bytes")
	}
}

func TestFormatNames(t *testing.T) {
	for _, f := range []Format{SHA1, SHA256} {
		if g, err := ParseFormat(f.String()); err != nil || g != f {
			t.Errorf("ParseFormat(%q) = %v, %v", f, g, err)
		}
	}
	if _, err := ParseFormat("md5"); err == nil {
		t.Error("ParseFormat accepted md5")
	}
}
