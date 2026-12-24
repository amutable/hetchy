package repo

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// testEntries makes n entries in pack order with random ids, some at
// offsets past 2 GiB (which a pack index keeps in its 64-bit table), and
// enough of them that the index spans several blocks.
func testEntries(n int) []packEntryRecord {
	rng := rand.New(rand.NewPCG(1, 2))
	es := make([]packEntryRecord, n)
	off := int64(12)
	for i := range es {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(i))
		es[i] = packEntryRecord{offset: off, crc: rng.Uint32(), hash: sha1ID(sha1.Sum(b[:]))}
		off += 1 + rng.Int64N(100)
		if i == n*3/4 {
			off += 3 << 30
		}
	}
	return es
}

func putObject(t *testing.T, r *Repos, key string, data []byte) *objectReader {
	t.Helper()
	if _, err := r.Store.Put(context.Background(), key, bytes.NewReader(data), store.Condition{}); err != nil {
		t.Fatal(err)
	}
	return &objectReader{context.Background(), r, key, int64(len(data)), smallBlock}
}

// An index read in place finds what go-git's reading of the whole finds.
func TestPackIndexInPlace(t *testing.T) {
	es := testEntries(200_000)
	checksum := plumbing.Hash(sha1.Sum([]byte("pack")))
	w := new(idxfile.Writer)
	for _, e := range es {
		w.Add(goGitHash(e.hash), uint64(e.offset), e.crc)
	}
	if err := w.OnFooter(checksum); err != nil {
		t.Fatal(err)
	}
	mem, err := w.Index()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := idxfile.NewEncoder(&buf).Encode(mem); err != nil {
		t.Fatal(err)
	}
	if buf.Len() <= readBlock {
		t.Fatalf("index of %d bytes does not span blocks", buf.Len())
	}

	r := &Repos{Store: memstore.New()}
	or := putObject(t, r, "idx", buf.Bytes())
	head, err := loadIdxHead(or, checksum.String(), oid.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if head.count != int64(len(es)) || head.large == 0 {
		t.Fatalf("count %d, large %d", head.count, head.large)
	}
	x := &packIndex{head, or}
	// In blocks small enough that a fanout bucket spans many, lookups
	// guess the block first (find), and must find the same.
	for _, bs := range []int64{smallBlock, 500, 64} {
		r := *or
		r.bs = bs
		x := &packIndex{head, &r}
		for _, e := range es {
			off, ok, err := x.findOffset(e.hash)
			if err != nil || !ok || off != e.offset {
				t.Fatalf("blocks of %d: %s: offset %d, %v, %v; want %d", bs, e.hash, off, ok, err, e.offset)
			}
		}
		for i := range 1000 {
			h := sha1ID(sha1.Sum([]byte{byte(i), byte(i >> 8), 'x'}))
			if _, ok, err := x.findOffset(h); ok || err != nil {
				t.Fatalf("blocks of %d: %s: found, %v", bs, h, err)
			}
		}
	}
	var ids []oid.ID
	if err := x.eachID(func(h oid.ID) error { ids = append(ids, h); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(ids) != len(es) || !slices.IsSortedFunc(ids, oid.ID.Compare) {
		t.Fatalf("eachID gave %d ids, sorted %v", len(ids), slices.IsSortedFunc(ids, oid.ID.Compare))
	}

	if _, err := loadIdxHead(or, plumbing.ZeroHash.String(), oid.SHA1); err == nil {
		t.Fatal("index accepted for another pack")
	}
	if _, err := loadIdxHead(putObject(t, r, "short", buf.Bytes()[:buf.Len()-8]), checksum.String(), oid.SHA1); err == nil {
		t.Fatal("truncated index accepted")
	}
	if _, err := loadIdxHead(or, checksum.String(), oid.SHA256); err == nil {
		t.Fatal("a SHA-1 index read as SHA-256")
	}
}

// An entry list ends each entry where the next begins, and reads straight
// through in pack order.
func TestEntryListInPlace(t *testing.T) {
	es := testEntries(200_000)
	checksum := sha1ID(sha1.Sum([]byte("pack")))
	packSize := es[len(es)-1].offset + 50 + 20
	var buf bytes.Buffer
	lw, err := newEntryListWriter(&buf, int64(len(es)), checksum)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if err := lw.add(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := lw.flush(); err != nil {
		t.Fatal(err)
	}
	if int64(buf.Len()) != entryListSize(int64(len(es)), oid.SHA1) {
		t.Fatalf("entry list is %d bytes, want %d", buf.Len(), entryListSize(int64(len(es)), oid.SHA1))
	}
	if lw.add(es[0]) == nil {
		t.Fatal("entry out of order accepted")
	}

	r := &Repos{Store: memstore.New()}
	or := putObject(t, r, "entries", buf.Bytes())
	count, err := loadEntryCount(or, checksum.String(), oid.SHA1)
	if err != nil || count != int64(len(es)) {
		t.Fatalf("count %d, %v", count, err)
	}
	if _, err := loadEntryCount(or, checksum.String(), oid.SHA256); err == nil {
		t.Fatal("a SHA-1 entry list read as SHA-256")
	}
	l := &entryList{or, count, packSize, oid.SHA1}
	end := func(i int) int64 {
		if i+1 < len(es) {
			return es[i+1].offset
		}
		return packSize - 20
	}
	for i, e := range es {
		crc, got, err := l.entry(e.offset)
		if err != nil || crc != e.crc || got != end(i) {
			t.Fatalf("entry at %d: crc %08x, end %d, %v; want %08x, %d", e.offset, crc, got, err, e.crc, end(i))
		}
	}
	if _, _, err := l.entry(es[10].offset + 1); err == nil {
		t.Fatal("found an entry between entries")
	}
	i := 0
	err = l.each(func(e packEntryRecord, got int64) error {
		if e != es[i] || got != end(i) {
			t.Fatalf("entry %d: %+v ending %d; want %+v ending %d", i, e, got, es[i], end(i))
		}
		i++
		return nil
	})
	if err != nil || i != len(es) {
		t.Fatalf("each gave %d entries, %v", i, err)
	}
	if _, err := loadEntryCount(or, plumbing.ZeroHash.String(), oid.SHA1); err == nil {
		t.Fatal("entry list accepted for another pack")
	}
}
