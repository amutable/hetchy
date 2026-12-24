// Package memstore is an in-memory store.Store, for tests of code built on
// the store.
package memstore

import (
	"bytes"
	"context"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/amutable/hetchy/internal/store"
)

type entry struct {
	data     []byte
	version  store.Version
	modified time.Time
}

// Store is an in-memory store.Store. The zero value is not usable; call New.
type Store struct {
	// Now is the store's clock, for Object.Modified; nil means time.Now.
	// Set it before use.
	Now func() time.Time

	mu      sync.Mutex
	objects map[string]entry
	next    uint64
}

// New returns an empty Store.
func New() *Store {
	return &Store{objects: map[string]entry{}}
}

var _ store.Store = (*Store)(nil)

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.objects[key]
	if !ok {
		return nil, store.Object{}, store.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(e.data)), obj(key, e), nil
}

func (s *Store) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.objects[key]
	if !ok {
		return nil, store.ErrNotFound
	}
	size := int64(len(e.data))
	if offset > size {
		offset = size
	}
	end := size
	if length >= 0 && offset+length < size {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(e.data[offset:end])), nil
}

func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.objects[key]
	if !ok {
		return store.Object{}, store.ErrNotFound
	}
	return obj(key, e), nil
}

func (s *Store) Put(ctx context.Context, key string, r io.Reader, cond store.Condition) (store.Object, error) {
	if !cond.Valid() {
		return store.Object{}, store.ErrInvalidCondition
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return store.Object{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, exists := s.objects[key]
	switch {
	case cond.IfAbsent && exists:
		return store.Object{}, store.ErrPrecondition
	case cond.IfMatch != "" && (!exists || cur.version != cond.IfMatch):
		return store.Object{}, store.ErrPrecondition
	}
	s.next++
	e := entry{data: data, version: store.Version(strconv.FormatUint(s.next, 10)), modified: s.now()}
	s.objects[key] = e
	return obj(key, e), nil
}

func (s *Store) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *Store) List(ctx context.Context, prefix string, fn func(store.Object) error) error {
	s.mu.Lock()
	var objs []store.Object
	for k, e := range s.objects {
		if strings.HasPrefix(k, prefix) {
			objs = append(objs, obj(k, e))
		}
	}
	s.mu.Unlock()
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	for _, o := range objs {
		if err := fn(o); err != nil {
			return err
		}
	}
	return nil
}

func obj(key string, e entry) store.Object {
	return store.Object{Key: key, Version: e.version, Size: int64(len(e.data)), Modified: e.modified}
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
