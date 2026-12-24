// Package dirstore is a store.Store on a directory: each object is a file at
// its key's path. It is for the recovery commands, run on a copy of a bucket
// (as `gcloud storage rsync` or `aws s3 sync` makes one), and for scratch
// space.
//
// Its conditional writes hold among the users of one Store, not between
// processes, so a directory cannot be served from: two servers on it would
// overwrite each other's changes.
package dirstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/amutable/hetchy/internal/store"
)

// Store is a store.Store on one directory.
type Store struct {
	root string

	mu sync.Mutex // held while a write checks its condition and lands
	// last is the newest modification time given to a file: each write
	// gets a later one, which is its version.
	last time.Time
}

var _ store.Store = (*Store)(nil)

// New returns the store on an existing directory.
func New(root string) (*Store, error) {
	fi, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("dirstore: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("dirstore: %s is not a directory", root)
	}
	return &Store{root: root}, nil
}

// tempPrefix starts the names of files being written, which are not objects.
const tempPrefix = ".tmp-"

func (s *Store) path(key string) (string, error) {
	if !filepath.IsLocal(filepath.FromSlash(key)) || strings.HasSuffix(key, "/") {
		return "", fmt.Errorf("dirstore: %q cannot be a file's name", key)
	}
	return filepath.Join(s.root, filepath.FromSlash(key)), nil
}

func object(key string, fi fs.FileInfo) store.Object {
	return store.Object{
		Key: key, Size: fi.Size(), Modified: fi.ModTime(),
		Version: store.Version(fmt.Sprintf("%d-%d", fi.ModTime().UnixNano(), fi.Size())),
	}
}

// mapErr turns a missing file, or one whose directory is missing or is
// itself an object, into store.ErrNotFound.
func mapErr(err error) error {
	if errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "not a directory") {
		return fmt.Errorf("%w: %v", store.ErrNotFound, err)
	}
	return err
}

func (s *Store) open(key string) (*os.File, fs.FileInfo, error) {
	p, err := s.path(key)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, mapErr(err)
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%w: %s is not a file", store.ErrNotFound, p)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	f, fi, err := s.open(key)
	if err != nil {
		return nil, store.Object{}, err
	}
	return f, object(key, fi), nil
}

func (s *Store) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	f, fi, err := s.open(key)
	if err != nil {
		return nil, err
	}
	n := max(fi.Size()-offset, 0)
	if length >= 0 {
		n = min(n, length)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(f, offset, n), f}, nil
}

func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	p, err := s.path(key)
	if err != nil {
		return store.Object{}, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return store.Object{}, mapErr(err)
	}
	if !fi.Mode().IsRegular() {
		return store.Object{}, store.ErrNotFound
	}
	return object(key, fi), nil
}

// Put writes a file beside the object and renames it into place, so a
// reader sees the old content or the new, whole.
func (s *Store) Put(ctx context.Context, key string, r io.Reader, cond store.Condition) (store.Object, error) {
	if !cond.Valid() {
		return store.Object{}, store.ErrInvalidCondition
	}
	p, err := s.path(key)
	if err != nil {
		return store.Object{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
		return store.Object{}, err
	}
	f, err := os.CreateTemp(filepath.Dir(p), tempPrefix+"*")
	if err != nil {
		return store.Object{}, err
	}
	defer os.Remove(f.Name()) // fails once it is renamed
	_, err = io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return store.Object{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.Stat(ctx, key)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Object{}, err
	}
	if cond.IfAbsent && exists || cond.IfMatch != "" && (!exists || cur.Version != cond.IfMatch) {
		return store.Object{}, store.ErrPrecondition
	}
	t := time.Now()
	if !t.After(s.last) {
		t = s.last.Add(time.Microsecond)
	}
	if exists && !t.After(cur.Modified) {
		t = cur.Modified.Add(time.Microsecond)
	}
	s.last = t
	if err := os.Chtimes(f.Name(), t, t); err != nil {
		return store.Object{}, err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return store.Object{}, err
	}
	return s.Stat(ctx, key)
}

func (s *Store) Delete(ctx context.Context, key string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(p); err != nil && !errors.Is(mapErr(err), store.ErrNotFound) {
		return err
	}
	return nil
}

func (s *Store) List(ctx context.Context, prefix string, fn func(store.Object) error) error {
	// Only the prefix's own directory can hold matches.
	dir := s.root
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		p, err := s.path(prefix[:i])
		if err != nil {
			return err
		}
		dir = p
	}
	var objs []store.Object
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // nothing there, or deleted since its directory was read
			}
			return err
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), tempPrefix) || !strings.HasPrefix(key, prefix) {
			return ctx.Err()
		}
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		objs = append(objs, object(key, fi))
		return nil
	})
	if err != nil {
		return err
	}
	// A directory's order is not the keys': "a-b" sorts before "a/b".
	slices.SortFunc(objs, func(a, b store.Object) int { return strings.Compare(a.Key, b.Key) })
	for _, o := range objs {
		if err := fn(o); err != nil {
			return err
		}
	}
	return nil
}
