package store

import (
	"context"
	"io"
	"time"
)

// Slow adds an object store's delays to Store, which answers at once (the
// memory store, or an emulator on the same machine), so that work which is
// fast locally only because each call is can be seen to be slow, and made
// fast, without deploying. It is for measurement, never for serving.
//
// Every call waits Latency before it begins (a write, WriteLatency), and
// reads and writes move at most BytesPerSecond (0: unlimited). For GCS in
// the same region as a Cloud Run service, about 30 ms to a read's first
// byte, 60 ms for a write, and 100 MB/s on one stream are typical.
type Slow struct {
	Store
	Latency, WriteLatency time.Duration
	BytesPerSecond        int64
}

func (s *Slow) wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Slow) Get(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	if err := s.wait(ctx, s.Latency); err != nil {
		return nil, Object{}, err
	}
	rc, o, err := s.Store.Get(ctx, key)
	if err != nil {
		return nil, o, err
	}
	return s.throttle(rc), o, nil
}

func (s *Slow) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := s.wait(ctx, s.Latency); err != nil {
		return nil, err
	}
	rc, err := s.Store.GetRange(ctx, key, offset, length)
	if err != nil {
		return nil, err
	}
	return s.throttle(rc), nil
}

func (s *Slow) Stat(ctx context.Context, key string) (Object, error) {
	if err := s.wait(ctx, s.Latency); err != nil {
		return Object{}, err
	}
	return s.Store.Stat(ctx, key)
}

func (s *Slow) Put(ctx context.Context, key string, r io.Reader, cond Condition) (Object, error) {
	if err := s.wait(ctx, s.WriteLatency); err != nil {
		return Object{}, err
	}
	if s.BytesPerSecond > 0 {
		tr := &throttled{ReadCloser: io.NopCloser(r), rate: s.BytesPerSecond, start: time.Now()}
		if rs, ok := r.(io.ReadSeeker); ok {
			return s.Store.Put(ctx, key, &throttledSeeker{tr, rs}, cond)
		}
		return s.Store.Put(ctx, key, tr, cond)
	}
	return s.Store.Put(ctx, key, r, cond)
}

func (s *Slow) Delete(ctx context.Context, key string) error {
	if err := s.wait(ctx, s.WriteLatency); err != nil {
		return err
	}
	return s.Store.Delete(ctx, key)
}

func (s *Slow) List(ctx context.Context, prefix string, fn func(Object) error) error {
	if err := s.wait(ctx, s.Latency); err != nil {
		return err
	}
	return s.Store.List(ctx, prefix, fn)
}

func (s *Slow) throttle(rc io.ReadCloser) io.ReadCloser {
	if s.BytesPerSecond <= 0 {
		return rc
	}
	return &throttled{ReadCloser: rc, rate: s.BytesPerSecond, start: time.Now()}
}

// throttled delivers its bytes no faster than rate a second, from start.
type throttled struct {
	io.ReadCloser
	rate  int64
	start time.Time
	n     int64
}

func (t *throttled) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	t.n += int64(n)
	due := t.start.Add(time.Duration(float64(t.n) / float64(t.rate) * float64(time.Second)))
	if d := time.Until(due); d > 0 {
		time.Sleep(d)
	}
	return n, err
}

type throttledSeeker struct {
	*throttled
	rs io.ReadSeeker
}

func (t *throttledSeeker) Seek(offset int64, whence int) (int64, error) {
	return t.rs.Seek(offset, whence)
}
