package repo

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// lagged answers ranged reads after a delay, so that readers overlap.
type lagged struct{ store.Store }

func (s lagged) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	time.Sleep(20 * time.Millisecond)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Store.GetRange(ctx, key, off, n)
}

// Readers that need the same block at once read it from the store once,
// however far each reads ahead; and each gets the right bytes.
func TestConcurrentReadsShareBlocks(t *testing.T) {
	ctx := context.Background()
	const bs = 1 << 10
	data := make([]byte, 8*bs)
	for i := range data {
		data[i] = byte(i * 7)
	}
	mem := memstore.New()
	if _, err := mem.Put(ctx, "obj", bytes.NewReader(data), store.Condition{}); err != nil {
		t.Fatal(err)
	}
	ms := &store.Metered{Store: lagged{mem}}
	r := &Repos{Store: ms}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 16 {
		wg.Go(func() {
			<-start
			off := int64(i * 37)
			p := make([]byte, 100)
			// Each reads ahead 0 to 3 blocks.
			ahead := int64(i%4) * bs
			if _, err := r.readAt(ctx, "obj", int64(len(data)), bs, p, off, ahead); err != nil {
				t.Error(err)
				return
			}
			if !bytes.Equal(p, data[off:off+100]) {
				t.Errorf("reader %d read the wrong bytes", i)
			}
		})
	}
	close(start)
	wg.Wait()
	// Blocks 0 to 3 are wanted, each read at most once.
	if n := ms.Total.BytesRead.Load(); n > 4*bs {
		t.Fatalf("16 readers of 4 blocks read %d bytes from the store, %d blocks' worth", n, n/bs)
	}
}

// A reader whose read of a block fails leaves its waiters to read it
// themselves; none waits forever.
func TestWaitersOutliveAFailedRead(t *testing.T) {
	ctx := context.Background()
	const bs = 1 << 10
	data := bytes.Repeat([]byte{9}, 2*bs)
	mem := memstore.New()
	if _, err := mem.Put(ctx, "obj", bytes.NewReader(data), store.Condition{}); err != nil {
		t.Fatal(err)
	}
	r := &Repos{Store: lagged{mem}}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	// The first reader's context is already over, so its read fails;
	// one started meanwhile still gets the block.
	var wg sync.WaitGroup
	wg.Go(func() {
		r.readAt(gone, "obj", int64(len(data)), bs, make([]byte, 10), 0, 0)
	})
	p := make([]byte, 10)
	if _, err := r.readAt(ctx, "obj", int64(len(data)), bs, p, 0, 0); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if !bytes.Equal(p, data[:10]) {
		t.Fatal("wrong bytes")
	}
}
