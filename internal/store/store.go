// Package store is Hetchy's view of an object store: a flat namespace of
// immutable-by-default blobs with conditional writes. Everything Hetchy keeps
// lives behind this interface, so a backend is all it takes to run on a new
// cloud or on-prem bucket.
package store

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound is returned when the key does not exist.
var ErrNotFound = errors.New("store: object not found")

// ErrPrecondition is returned when a conditional write is refused because the
// object's current state does not match the Condition.
var ErrPrecondition = errors.New("store: precondition failed")

// Version identifies one write of one object. It is opaque: an ETag on S3, a
// generation number on GCS. Two versions are equal only if they name the same
// write; compare them with ==.
type Version string

// Condition restricts a write to a known prior state. The zero Condition
// writes unconditionally. At most one field may be set.
type Condition struct {
	// IfAbsent writes only if the key does not exist.
	IfAbsent bool
	// IfMatch writes only if the key exists and its current version is this.
	IfMatch Version
}

// Valid reports whether at most one field of c is set.
func (c Condition) Valid() bool {
	return !(c.IfAbsent && c.IfMatch != "")
}

// ErrInvalidCondition is returned for a Condition with both fields set.
var ErrInvalidCondition = errors.New("store: IfAbsent and IfMatch are mutually exclusive")

// Object describes a stored object.
type Object struct {
	Key     string
	Version Version
	Size    int64
	// Modified is when the store last wrote the object, by the store's
	// clock. Backends fill it in Stat and List; Put and Get may leave it
	// zero.
	Modified time.Time
}

// Store is an object store with conditional writes.
//
// Implementations must make Put with a Condition atomic: of any number of
// concurrent writers holding the same Condition, at most one succeeds and the
// rest get ErrPrecondition.
type Store interface {
	// Get opens the object for reading. The caller closes the reader.
	Get(ctx context.Context, key string) (io.ReadCloser, Object, error)

	// GetRange reads length bytes starting at offset. A negative length
	// reads to the end.
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)

	// Stat returns the object's metadata without reading it.
	Stat(ctx context.Context, key string) (Object, error)

	// Put writes the object, subject to cond. On ErrPrecondition nothing was
	// written by this call.
	Put(ctx context.Context, key string, r io.Reader, cond Condition) (Object, error)

	// Delete removes the object. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error

	// List calls fn for every object whose key starts with prefix, in
	// lexical key order. Returning an error from fn stops the listing and
	// List returns that error.
	List(ctx context.Context, prefix string, fn func(Object) error) error
}

// Retention is what a bucket keeps of objects after they are deleted or
// overwritten: GCS soft delete, or S3 versioning. Hetchy deletes collected
// packs and replaces each repository's manifest on every write, so retained
// copies are billed storage.
type Retention struct {
	// Enabled reports that deleted or replaced objects are kept.
	Enabled bool
	// Kind names the mechanism ("soft delete", "versioning").
	Kind string
	// Duration is how long they are kept; zero means until something else
	// (a lifecycle rule) removes them.
	Duration time.Duration
}

// RetentionReporter is implemented by stores that can report their bucket's
// Retention. Reading it may need more permission than reading and writing
// objects.
type RetentionReporter interface {
	Retention(ctx context.Context) (Retention, error)
}

// ReadAll reads a whole object.
func ReadAll(ctx context.Context, s Store, key string) ([]byte, Object, error) {
	r, obj, err := s.Get(ctx, key)
	if err != nil {
		return nil, Object{}, err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, Object{}, err
	}
	return b, obj, nil
}
