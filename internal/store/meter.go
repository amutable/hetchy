package store

import (
	"context"
	"io"
	"sync/atomic"
	"time"
)

// Meter counts what store operations cost: operations by the classes
// object stores bill differently (writes and lists cost about ten times
// reads on GCS and S3), and bytes each way.
type Meter struct {
	Reads, Writes, Lists, Deletes atomic.Int64
	BytesRead, BytesWritten       atomic.Int64
	// ReadWait is the time reads waited for their responses, summed, and
	// ReadWaitMax the longest; SlowReads counts those over SlowRead. A
	// request that reads many objects at once waits on the slowest of each
	// batch, so it is the tail of reads' latency that sets its time, which
	// a sum or a count of reads does not show.
	ReadWait, ReadWaitMax atomic.Int64 // nanoseconds
	SlowReads             atomic.Int64
	// Stats and StatWait count metadata reads (Stat) and their waits
	// apart from data reads (Stats are counted in Reads too): on GCS a
	// metadata read is served without touching data, and how much faster
	// it is decides where revalidation could replace reading.
	Stats, StatWait atomic.Int64
}

// SlowRead is the latency over which a read counts as slow.
const SlowRead = 100 * time.Millisecond

// waited records a read that waited d for its response.
func (m *Meter) waited(d time.Duration) {
	m.ReadWait.Add(int64(d))
	for {
		old := m.ReadWaitMax.Load()
		if int64(d) <= old || m.ReadWaitMax.CompareAndSwap(old, int64(d)) {
			break
		}
	}
	if d > SlowRead {
		m.SlowReads.Add(1)
	}
}

type meterKey struct{}

// WithMeter returns a context whose store operations, through a Metered
// store, are counted in m.
func WithMeter(ctx context.Context, m *Meter) context.Context {
	return context.WithValue(ctx, meterKey{}, m)
}

// MeterFrom returns the context's meter, if it has one.
func MeterFrom(ctx context.Context) (*Meter, bool) {
	m, ok := ctx.Value(meterKey{}).(*Meter)
	return m, ok
}

// Metered counts every operation on Store in the context's meter, if any,
// and in Total.
type Metered struct {
	Store
	Total Meter
}

func (s *Metered) meters(ctx context.Context) []*Meter {
	if m, ok := MeterFrom(ctx); ok {
		return []*Meter{&s.Total, m}
	}
	return []*Meter{&s.Total}
}

func (s *Metered) Get(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	ms := s.meters(ctx)
	for _, m := range ms {
		m.Reads.Add(1)
	}
	start := time.Now()
	rc, o, err := s.Store.Get(ctx, key)
	for _, m := range ms {
		m.waited(time.Since(start))
	}
	if err != nil {
		return nil, o, err
	}
	return &countingReader{ReadCloser: rc, read: ms}, o, nil
}

func (s *Metered) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	ms := s.meters(ctx)
	for _, m := range ms {
		m.Reads.Add(1)
	}
	start := time.Now()
	rc, err := s.Store.GetRange(ctx, key, offset, length)
	for _, m := range ms {
		m.waited(time.Since(start))
	}
	if err != nil {
		return nil, err
	}
	return &countingReader{ReadCloser: rc, read: ms}, nil
}

func (s *Metered) Stat(ctx context.Context, key string) (Object, error) {
	ms := s.meters(ctx)
	start := time.Now()
	o, err := s.Store.Stat(ctx, key)
	for _, m := range ms {
		m.Reads.Add(1)
		m.Stats.Add(1)
		m.StatWait.Add(int64(time.Since(start)))
	}
	return o, err
}

func (s *Metered) Put(ctx context.Context, key string, r io.Reader, cond Condition) (Object, error) {
	ms := s.meters(ctx)
	for _, m := range ms {
		m.Writes.Add(1)
	}
	// A seekable reader stays seekable: stores rely on it to know the
	// length and to retry (a retry's bytes are counted again).
	cr := &countingReader{ReadCloser: io.NopCloser(r), written: ms}
	if rs, ok := r.(io.ReadSeeker); ok {
		return s.Store.Put(ctx, key, &countingReadSeeker{cr, rs}, cond)
	}
	return s.Store.Put(ctx, key, cr, cond)
}

type countingReadSeeker struct {
	*countingReader
	rs io.ReadSeeker
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return c.rs.Seek(offset, whence)
}

func (s *Metered) Delete(ctx context.Context, key string) error {
	for _, m := range s.meters(ctx) {
		m.Deletes.Add(1)
	}
	return s.Store.Delete(ctx, key)
}

func (s *Metered) List(ctx context.Context, prefix string, fn func(Object) error) error {
	for _, m := range s.meters(ctx) {
		m.Lists.Add(1)
	}
	return s.Store.List(ctx, prefix, fn)
}

// countingReader counts bytes read through it as read from the store, or,
// with written set, as written to it.
type countingReader struct {
	io.ReadCloser
	read, written []*Meter
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	for _, m := range c.read {
		m.BytesRead.Add(int64(n))
	}
	for _, m := range c.written {
		m.BytesWritten.Add(int64(n))
	}
	return n, err
}
