package testenv

import (
	"context"
	"io"
	"strings"

	"github.com/amutable/hetchy/internal/store"
)

// Prefixed confines a store to keys under prefix, so tests can share a
// bucket.
func Prefixed(s store.Store, prefix string) store.Store { return &prefixed{s, prefix} }

type prefixed struct {
	s      store.Store
	prefix string
}

func (p *prefixed) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	r, o, err := p.s.Get(ctx, p.prefix+key)
	o.Key = key
	return r, o, err
}

func (p *prefixed) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	return p.s.GetRange(ctx, p.prefix+key, off, n)
}

func (p *prefixed) Stat(ctx context.Context, key string) (store.Object, error) {
	o, err := p.s.Stat(ctx, p.prefix+key)
	o.Key = key
	return o, err
}

func (p *prefixed) Put(ctx context.Context, key string, r io.Reader, c store.Condition) (store.Object, error) {
	o, err := p.s.Put(ctx, p.prefix+key, r, c)
	o.Key = key
	return o, err
}

func (p *prefixed) Delete(ctx context.Context, key string) error {
	return p.s.Delete(ctx, p.prefix+key)
}

func (p *prefixed) List(ctx context.Context, prefix string, fn func(store.Object) error) error {
	return p.s.List(ctx, p.prefix+prefix, func(o store.Object) error {
		o.Key = strings.TrimPrefix(o.Key, p.prefix)
		return fn(o)
	})
}
