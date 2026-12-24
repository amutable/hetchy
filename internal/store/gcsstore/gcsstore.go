// Package gcsstore is a store.Store on a Google Cloud Storage bucket.
// Conditional writes use GCS generation preconditions.
package gcsstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/amutable/hetchy/internal/store"
)

// Store is a store.Store on one GCS bucket.
type Store struct {
	client *storage.Client
	bucket *storage.BucketHandle
}

var _ store.Store = (*Store)(nil)

// New connects to bucket with Application Default Credentials, or to the
// emulator named by STORAGE_EMULATOR_HOST when that is set.
func New(ctx context.Context, bucket string, opts ...option.ClientOption) (*Store, error) {
	if bucket == "" {
		return nil, errors.New("gcsstore: no bucket")
	}
	c, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("gcsstore: %w", err)
	}
	return &Store{client: c, bucket: c.Bucket(bucket)}, nil
}

// Client returns the underlying GCS client.
func (s *Store) Client() *storage.Client { return s.client }

// Close releases the client.
func (s *Store) Close() error { return s.client.Close() }

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	r, err := s.bucket.Object(key).NewReader(ctx)
	if err != nil {
		return nil, store.Object{}, mapErr(err)
	}
	return r, store.Object{Key: key, Version: version(r.Attrs.Generation), Size: r.Attrs.Size}, nil
}

func (s *Store) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	r, err := s.bucket.Object(key).NewRangeReader(ctx, offset, length)
	if err != nil {
		return nil, mapErr(err)
	}
	return r, nil
}

func (s *Store) Stat(ctx context.Context, key string) (store.Object, error) {
	a, err := s.bucket.Object(key).Attrs(ctx)
	if err != nil {
		return store.Object{}, mapErr(err)
	}
	return store.Object{Key: key, Version: version(a.Generation), Size: a.Size, Modified: a.Updated}, nil
}

func (s *Store) Put(ctx context.Context, key string, r io.Reader, cond store.Condition) (store.Object, error) {
	if !cond.Valid() {
		return store.Object{}, store.ErrInvalidCondition
	}
	o := s.bucket.Object(key)
	switch {
	case cond.IfAbsent:
		o = o.If(storage.Conditions{DoesNotExist: true})
	case cond.IfMatch != "":
		gen, err := strconv.ParseInt(string(cond.IfMatch), 10, 64)
		if err != nil {
			// Not a version this store ever issued, so it cannot match.
			return store.Object{}, fmt.Errorf("%w: version %q is not a GCS generation", store.ErrPrecondition, cond.IfMatch)
		}
		o = o.If(storage.Conditions{GenerationMatch: gen})
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := o.NewWriter(ctx)
	if _, err := io.Copy(w, r); err != nil {
		cancel()
		w.Close()
		return store.Object{}, mapErr(err)
	}
	if err := w.Close(); err != nil {
		return store.Object{}, mapErr(err)
	}
	a := w.Attrs()
	return store.Object{Key: key, Version: version(a.Generation), Size: a.Size}, nil
}

func (s *Store) Delete(ctx context.Context, key string) error {
	err := mapErr(s.bucket.Object(key).Delete(ctx))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (s *Store) List(ctx context.Context, prefix string, fn func(store.Object) error) error {
	q := &storage.Query{Prefix: prefix}
	if err := q.SetAttrSelection([]string{"Name", "Generation", "Size", "Updated"}); err != nil {
		return err
	}
	it := s.bucket.Objects(ctx, q)
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return mapErr(err)
		}
		if err := fn(store.Object{Key: a.Name, Version: version(a.Generation), Size: a.Size, Modified: a.Updated}); err != nil {
			return err
		}
	}
}

// Retention reports the bucket's soft delete policy. It needs
// storage.buckets.get on the bucket (roles/storage.legacyBucketReader, for
// instance), which roles/storage.objectUser does not grant.
func (s *Store) Retention(ctx context.Context) (store.Retention, error) {
	a, err := s.bucket.Attrs(ctx)
	if err != nil {
		return store.Retention{}, mapErr(err)
	}
	r := store.Retention{Kind: "soft delete"}
	if p := a.SoftDeletePolicy; p != nil && p.RetentionDuration > 0 {
		r.Enabled, r.Duration = true, p.RetentionDuration
	}
	return r, nil
}

var _ store.RetentionReporter = (*Store)(nil)

func version(gen int64) store.Version { return store.Version(strconv.FormatInt(gen, 10)) }

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrObjectNotExist) {
		return fmt.Errorf("%w: %v", store.ErrNotFound, err)
	}
	var gErr *googleapi.Error
	if errors.As(err, &gErr) {
		switch gErr.Code {
		case http.StatusNotFound:
			return fmt.Errorf("%w: %v", store.ErrNotFound, err)
		case http.StatusPreconditionFailed:
			return fmt.Errorf("%w: %v", store.ErrPrecondition, err)
		}
	}
	return err
}
