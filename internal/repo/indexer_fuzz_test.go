package repo

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// seedPack encodes a small pack with deltas.
func seedPack(f *testing.F) []byte {
	mem := memory.NewStorage()
	var hashes []plumbing.Hash
	base := bytes.Repeat([]byte("a line that repeats in every version\n"), 40)
	for i := range 5 {
		v := append(bytes.Clone(base), byte('0'+i))
		h, err := storeObject(mem, plumbing.BlobObject, v)
		if err != nil {
			f.Fatal(err)
		}
		hashes = append(hashes, h)
	}
	var buf bytes.Buffer
	if _, err := packfile.NewEncoder(&buf, mem, false).Encode(hashes, 10); err != nil {
		f.Fatal(err)
	}
	return buf.Bytes()
}

// FuzzWritePack feeds arbitrary bytes to the streaming indexer, in chunks
// small enough that delta bases are read back from the store. Whatever it
// accepts must be stored exactly as sent, and every object its index names
// must read back.
func FuzzWritePack(f *testing.F) {
	seed := seedPack(f) // go-git's encoder writes SHA-1
	f.Add(seed, uint8(64))
	f.Add(seed[:len(seed)-25], uint8(17))
	f.Add(append(bytes.Clone(seed), 'x'), uint8(200))
	f.Fuzz(writePackFuzz(oid.SHA1))
}

// FuzzWritePackSHA256 is FuzzWritePack for SHA-256 packs, seeded with
// Git's own, with offset deltas and with reference deltas (whose bases are
// named by 32-byte ids).
func FuzzWritePackSHA256(f *testing.F) {
	for _, flags := range []string{"--delta-base-offset", ""} {
		seed := gitSeedPack(f, flags)
		f.Add(seed, uint8(64))
		f.Add(seed[:len(seed)-40], uint8(17))
		f.Add(append(bytes.Clone(seed), 'x'), uint8(200))
	}
	f.Fuzz(writePackFuzz(oid.SHA256))
}

// gitSeedPack has Git pack a small SHA-256 history with deltas.
func gitSeedPack(f *testing.F, flags string) []byte {
	src := testenv.GitRepoFormat(f, "sha256")
	base := strings.Repeat("a line that repeats in every version\n", 40)
	for i := range 5 {
		testenv.Commit(f, src, fmt.Sprint(i), map[string]string{"f": base + fmt.Sprint(i)})
	}
	cmd := exec.Command("sh", "-c", "git rev-list --objects --all | git pack-objects --stdout "+flags)
	cmd.Dir = src
	out, err := cmd.Output()
	if err != nil {
		f.Fatalf("pack-objects: %v", err)
	}
	return out
}

// writePackFuzz checks what WritePack makes of arbitrary bytes in a
// repository of the given format.
func writePackFuzz(format oid.Format) func(t *testing.T, data []byte, chunk uint8) {
	return func(t *testing.T, data []byte, chunk uint8) {
		ctx := context.Background()
		s := memstore.New()
		// Chunks of 64 bytes and up: a small pack still spans many, and
		// smaller ones (a chunk a byte) made reading back so slow that
		// fuzzing ran a tenth as many inputs. (Pauses with no inputs run are
		// the fuzzer minimising what it found, up to a minute each unless
		// -fuzzminimizetime is lowered.)
		repos := &Repos{Store: s, ChunkSize: int(chunk) + 64, DefaultObjectFormat: format}
		snap, err := repos.Open(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		defer snap.Close()
		name, _, err := snap.WritePack(ctx, bytes.NewReader(data))
		if err != nil {
			return
		}
		d, err := repos.loadDescriptor(ctx, "r", name)
		if err != nil {
			t.Fatal(err)
		}
		var stored []byte
		for i := range d.Chunks {
			b, _, err := store.ReadAll(ctx, s, manifest.ChunkKey("r", d.Upload, i))
			if err != nil {
				t.Fatal(err)
			}
			stored = append(stored, b...)
		}
		if !bytes.Equal(stored, data) {
			t.Fatalf("stored %d bytes, sent %d", len(stored), len(data))
		}
		p := snap.Storer.packs[0]
		err = p.entries.each(func(e packEntryRecord, _ int64) error {
			if _, _, err := snap.Storer.object(e.hash); err != nil {
				t.Fatalf("object %s at %d: %v", e.hash, e.offset, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
