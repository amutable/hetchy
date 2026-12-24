package repo_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
)

// packBuilder writes packs by hand, including ones Git would never send,
// in object format f (zero: SHA-256, the format new repositories take).
type packBuilder struct {
	f     oid.Format
	body  bytes.Buffer
	count uint32
}

func (b *packBuilder) format() oid.Format {
	if b.f == 0 {
		return oid.SHA256
	}
	return b.f
}

func (b *packBuilder) header(typ byte, size int) {
	c := typ<<4 | byte(size&0x0f)
	size >>= 4
	for size > 0 {
		b.body.WriteByte(c | 0x80)
		c = byte(size & 0x7f)
		size >>= 7
	}
	b.body.WriteByte(c)
}

func (b *packBuilder) deflate(data []byte) {
	z := zlib.NewWriter(&b.body)
	z.Write(data)
	z.Close()
}

// blob adds a whole blob and returns its id.
func (b *packBuilder) blob(data []byte) oid.ID {
	b.count++
	b.header(3, len(data))
	b.deflate(data)
	return oid.Compute(b.format(), "blob", data)
}

// refDelta adds a delta on the object base.
func (b *packBuilder) refDelta(base oid.ID, delta []byte) {
	b.count++
	b.header(7, len(delta))
	b.body.Write(base.Bytes())
	b.deflate(delta)
}

func (b *packBuilder) bytes() []byte {
	var p bytes.Buffer
	p.WriteString("PACK")
	binary.Write(&p, binary.BigEndian, uint32(2))
	binary.Write(&p, binary.BigEndian, b.count)
	p.Write(b.body.Bytes())
	p.Write(oid.Sum(b.format(), p.Bytes()).Bytes())
	return p.Bytes()
}

func varint(n int) []byte {
	var out []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(out, c)
		}
		out = append(out, c|0x80)
	}
}

// copies is a delta that copies all of a base of size base, times times.
func copies(base, times int) []byte {
	d := append(varint(base), varint(base*times)...)
	for range times {
		d = append(d, 0x80|0x10|0x20, byte(base), byte(base>>8)) // copy from 0, size in two bytes
	}
	return d
}

func pushPack(t *testing.T, limit int64, pack []byte) error {
	t.Helper()
	repos, _ := newClockedRepos(t)
	repos.ChunkSize = 64
	repos.MaxObjectBytes = limit
	_, err := repos.Push(context.Background(), "r", nil, bytes.NewReader(pack), repo.PushOptions{})
	if ks := keys(t, repos.Store, "repos/r/"); err != nil && len(ks) != 0 {
		t.Errorf("refused push left %v", ks)
	}
	return err
}

func TestObjectSizeLimit(t *testing.T) {
	// A whole object over the limit is refused from its header.
	var big packBuilder
	big.blob(bytes.Repeat([]byte("x"), 10_000))
	var tooLarge *repo.ObjectTooLargeError
	if err := pushPack(t, 5_000, big.bytes()); !errors.As(err, &tooLarge) || tooLarge.Size != 10_000 {
		t.Fatalf("big blob: %v, want ObjectTooLargeError of 10000 bytes", err)
	}

	// A few bytes of delta that would expand a small base past the limit
	// are refused from the delta's header, before anything is expanded.
	var bomb packBuilder
	base := bomb.blob(bytes.Repeat([]byte("y"), 300))
	bomb.refDelta(base, copies(300, 100))
	if err := pushPack(t, 5_000, bomb.bytes()); !errors.As(err, &tooLarge) || tooLarge.Size != 30_000 {
		t.Fatalf("delta bomb: %v, want ObjectTooLargeError of 30000 bytes", err)
	}
	// Under a larger limit the same pack is fine.
	if err := pushPack(t, 50_000, bomb.bytes()); err != nil {
		t.Fatalf("delta under the limit: %v", err)
	}
}

func TestThinPackRefused(t *testing.T) {
	var thin packBuilder
	thin.refDelta(oid.Compute(thin.format(), "blob", []byte("not in the pack")), copies(10, 2))
	if err := pushPack(t, 0, thin.bytes()); err == nil || !strings.Contains(err.Error(), "thin pack") {
		t.Fatalf("thin pack: %v", err)
	}
}

// Reference deltas whose base is a delta that comes later in the pack
// resolve in a later round, and the index matches Git's, in either object
// format.
func TestDeltaOnLaterDelta(t *testing.T) {
	for _, f := range []oid.Format{oid.SHA1, oid.SHA256} {
		t.Run(f.String(), func(t *testing.T) {
			b := packBuilder{f: f}
			baseData := bytes.Repeat([]byte("z"), 40)
			base := oid.Compute(f, "blob", baseData)
			mid := oid.Compute(f, "blob", bytes.Repeat(baseData, 2))
			// The delta on mid comes first; mid (a delta on base) after it.
			b.refDelta(mid, copies(80, 3))
			b.refDelta(base, copies(40, 2))
			b.blob(baseData)
			pack := b.bytes()

			repos, _ := newClockedRepos(t)
			repos.ChunkSize = 64
			repos.DefaultObjectFormat = f
			ctx := context.Background()
			snap, err := repos.Open(ctx, "r")
			if err != nil {
				t.Fatal(err)
			}
			defer snap.Close()
			name, _, err := snap.WritePack(ctx, bytes.NewReader(pack))
			if err != nil {
				t.Fatal(err)
			}
			top := oid.Compute(f, "blob", bytes.Repeat(baseData, 6))
			for _, h := range []oid.ID{base, mid, top} {
				if !snap.Has(h) {
					t.Errorf("object %s missing", h)
				}
			}
			idx, _, err := readObject(repos, manifest.PackKey("r", name, "idx"))
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			os.WriteFile(filepath.Join(dir, "p.pack"), pack, 0o644)
			cmd := exec.Command("git", "index-pack", "--object-format="+f.String(), "-o", filepath.Join(dir, "p.idx"), filepath.Join(dir, "p.pack"))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git index-pack: %v: %s", err, out)
			}
			if want, _ := os.ReadFile(filepath.Join(dir, "p.idx")); !bytes.Equal(idx, want) {
				t.Fatal("index differs from git index-pack's")
			}
		})
	}
}

func readObject(repos *repo.Repos, key string) ([]byte, int, error) {
	var buf bytes.Buffer
	rc, _, err := repos.Store.Get(context.Background(), key)
	if err != nil {
		return nil, 0, err
	}
	defer rc.Close()
	n, err := buf.ReadFrom(rc)
	return buf.Bytes(), int(n), err
}
