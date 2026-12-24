package repo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// BenchmarkResolve indexes the pack in $HETCHY_BENCH_PACK (one Git wrote,
// with deltas; skipped without one) from an in-memory store, so that what
// it measures is the CPU indexing takes, not a store's reads: the first
// pass, and resolving deltas, the rate of which it reports.
//
//	git rev-list --objects main | git pack-objects --stdout --delta-base-offset >/tmp/p.pack
//	HETCHY_BENCH_PACK=/tmp/p.pack go test -run - -bench Resolve -benchtime 1x ./internal/repo
func BenchmarkResolve(b *testing.B) {
	path := os.Getenv("HETCHY_BENCH_PACK")
	if path == "" {
		b.Skip("HETCHY_BENCH_PACK names no pack")
	}
	pack, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for b.Loop() {
		repos := &Repos{Store: memstore.New(), MemoryBytes: 410 << 20}
		cw := &chunkWriter{ctx: ctx, repos: repos, repo: "r", upload: randomSuffix()}
		set := newSpillSet(ctx, repos, "r")
		var deltas int64
		var resolving time.Time // when the first deltas were resolved
		prog := func(stage string, done, total int64) {
			if stage == "Resolving deltas" {
				deltas = total
				if resolving.IsZero() {
					resolving = time.Now()
				}
			}
		}
		start := time.Now()
		if _, err := indexPack(newSpool(bytes.NewReader(pack), cw), oid.SHA1, repos.Sizes(), set, prog, nil); err != nil {
			b.Fatal(err)
		}
		end := time.Now()
		b.ReportMetric(resolving.Sub(start).Seconds(), "scan-s")
		b.ReportMetric(end.Sub(resolving).Seconds(), "resolve-s")
		b.ReportMetric(float64(deltas)/end.Sub(resolving).Seconds(), "deltas/s")
	}
}

// BenchmarkIndexMemory reports the heap indexing a push keeps per object of
// its pack, beyond what is spilled to the store: with a small spill budget,
// next to nothing, so a push's size is bounded by the store, not memory.
func BenchmarkIndexMemory(b *testing.B) {
	const n = 100_000
	mem := memory.NewStorage()
	hashes := make([]plumbing.Hash, n)
	for i := range hashes {
		h, err := storeObject(mem, plumbing.BlobObject, []byte(fmt.Sprintf("blob %d", i)))
		if err != nil {
			b.Fatal(err)
		}
		hashes[i] = h
	}
	var pack bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, mem, false).Encode(hashes, 0); err != nil {
		b.Fatal(err)
	}
	mem = nil
	ctx := context.Background()

	for b.Loop() {
		s := memstore.New()
		// No block cache: it is bounded, shared and not per object.
		repos := &Repos{Store: s, ChunkSize: 1 << 20, CacheMaxBytes: 1}
		cw := &chunkWriter{ctx: ctx, repos: repos, repo: "r", upload: randomSuffix()}
		set := newSpillSet(ctx, repos, "r")
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		sz := repos.Sizes()
		sz.Spill = 1 << 20
		x, err := indexPack(newSpool(bytes.NewReader(pack.Bytes()), cw), oid.SHA1, sz, set, progressFrom(context.Background()), nil)
		if err != nil {
			b.Fatal(err)
		}
		// What went to the in-memory store (chunks, spilled parts) would
		// be in the bucket: empty it before measuring.
		var stored []string
		s.List(ctx, "", func(o store.Object) error { stored = append(stored, o.Key); return nil })
		for _, k := range stored {
			s.Delete(ctx, k)
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/n, "B/object")
		runtime.KeepAlive(x)
		runtime.KeepAlive(cw)
	}
}
