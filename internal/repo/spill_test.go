package repo

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// A sorter returns its records in order, from memory or merged from many
// spilled runs, as many times as asked; and a spill reads back what was
// written to it.
func TestSorter(t *testing.T) {
	for name, limit := range map[string]int{"in memory": 1 << 20, "spilled runs": 64} {
		t.Run(name, func(t *testing.T) {
			r := &Repos{Store: memstore.New()}
			set := newSpillSet(context.Background(), r, "r")
			s := set.newSorter(8, limit, bytes.Compare)
			rng := rand.New(rand.NewPCG(3, 4))
			var want []uint64
			for range 5000 {
				v := rng.Uint64N(1000) // repeats, to check ties
				want = append(want, v)
				var b [8]byte
				binary.BigEndian.PutUint64(b[:], v)
				if err := s.add(b[:]); err != nil {
					t.Fatal(err)
				}
			}
			slices.Sort(want)
			for range 2 {
				var got []uint64
				if err := s.each(func(rec []byte) error { got = append(got, binary.BigEndian.Uint64(rec)); return nil }); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%d records out, %d in, or out of order", len(got), len(want))
				}
			}
			if spilled := len(s.runs) > 1; spilled != (limit < 1<<20) {
				t.Fatalf("%d runs with a limit of %d bytes", len(s.runs), limit)
			}
			set.remove()
		})
	}

	r := &Repos{Store: memstore.New()}
	set := newSpillSet(context.Background(), r, "r")
	sp := set.newSpill(100, 100)
	var want []byte
	for i := range 3000 {
		p := []byte{byte(i), byte(i >> 8), 7}
		want = append(want, p...)
		if err := sp.write(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := sp.seal(); err != nil {
		t.Fatal(err)
	}
	if len(sp.parts) < 2 || sp.mem != nil {
		t.Fatalf("spill of %d bytes held %d in memory, wrote %d parts", len(want), len(sp.mem), len(sp.parts))
	}
	var got bytes.Buffer
	rd := sp.reader()
	got.ReadFrom(rd)
	rd.Close()
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("spill read back %d bytes, %d written, or different", got.Len(), len(want))
	}
}

// A pack that holds an object twice is refused as a bad pack.
func TestDuplicateObjectRefused(t *testing.T) {
	mem := memory.NewStorage()
	h, err := storeObject(mem, plumbing.BlobObject, []byte("once"))
	if err != nil {
		t.Fatal(err)
	}
	var pack bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, mem, false).Encode([]plumbing.Hash{h}, 0); err != nil {
		t.Fatal(err)
	}
	// The same entry twice: count 2, the entry repeated, a new checksum.
	b := pack.Bytes()
	entry := b[12 : len(b)-20]
	twice := append(append(append([]byte{}, b[:12]...), entry...), entry...)
	binary.BigEndian.PutUint32(twice[8:], 2)
	sum := sha1.Sum(twice)
	twice = append(twice, sum[:]...)

	ctx := context.Background()
	repos := &Repos{Store: memstore.New(), DefaultObjectFormat: oid.SHA1} // go-git's encoder writes SHA-1
	snap, err := repos.Open(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	_, _, err = snap.WritePack(ctx, bytes.NewReader(twice))
	var bad *BadPackError
	var dup *DuplicateObjectError
	if !errors.As(err, &bad) || !errors.As(err, &dup) {
		t.Fatalf("WritePack = %v, want a bad pack holding a duplicate", err)
	}
}
