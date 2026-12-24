// Package manifest holds a repository's mutable state — its refs, the set of
// packs that make up its object database, and recent idempotency records — in
// one object per repository, changed only by compare-and-swap.
//
// Because every mutable fact about a repository is in that one object, a
// single conditional write makes a change visible atomically: a push's new
// pack and the refs that point into it appear together or not at all, and an
// API commit's ref update and its idempotency record cannot be separated by a
// crash.
package manifest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/amutable/hetchy/internal/store"
)

// CurrentFormat is the storage format of the manifests this server writes,
// and the highest it reads. It is raised for any change an older server
// would get wrong: one that keeps unknown top-level fields as they are, but
// drops unknown fields nested in those it knows, and gives a field it knows
// the meaning it knows (docs/ARCHITECTURE.md, Format versions).
const CurrentFormat = 1

// Manifest is a repository's mutable state. Parse reads one and Update
// writes it; both keep the top-level fields this server does not know, which
// encoding/json alone would drop.
type Manifest struct {
	// Format is the storage format of the repository. Every stored
	// manifest records one: Update sets it.
	Format int `json:"format"`
	// ObjectFormat is the repository's object format as Git names it
	// ("sha1" or "sha256"), set when the repository is created and never
	// changed.
	ObjectFormat string `json:"objectFormat,omitempty"`
	// Head is the symbolic ref HEAD points to, e.g. "refs/heads/main".
	Head string `json:"head"`
	// Refs maps full ref names to object ids (hex).
	Refs map[string]string `json:"refs"`
	// Packs names the packs that make up the object database, newest
	// first. A pack not listed here is not part of the repository, even
	// if its objects exist in the store.
	Packs []string `json:"packs"`
	// Idempotency maps a client's idempotency key to what its request
	// did, so a retry can be answered without being applied again.
	Idempotency map[string]Record `json:"idempotency,omitempty"`
	// Writers holds the random id of every write in the last WriterTTL,
	// with its time. A writer whose request failed ambiguously (timeout,
	// lost response) reads the manifest back and recognises its own write
	// by its id — even if other writes have landed since, which is why one
	// "last writer" id is not enough (specs/hazards/LastWriterOnly.cfg).
	Writers map[string]time.Time `json:"writers,omitempty"`
	// Confirmations holds the force pushes refused pending confirmation,
	// by ConfirmKey, with when each was refused: the same push again
	// within ConfirmWindow is applied, and uses it up
	// (specs/ForcePushConfirm.tla).
	Confirmations map[string]time.Time `json:"confirmations,omitempty"`
	// Retired holds the packs consolidation took off the list, with when:
	// requests that opened before may still read them, so garbage
	// collection spares each until its retirement is older than GCGrace
	// (specs/PackRetire.tla).
	Retired map[string]time.Time `json:"retired,omitempty"`

	// unknown holds the top-level fields this server does not know, by
	// name, as they are stored: a later release may add one without raising
	// the format, and a write by this server must not erase it.
	unknown map[string]json.RawMessage
}

// NewerFormatError refuses a repository stored in a format newer than this
// server knows. Reading it could misread it, and writing it could erase what
// this server does not see, so nothing is done with it.
type NewerFormatError struct {
	Repo string
	// Pack is the pack whose descriptor has the format; empty if it is
	// the manifest's.
	Pack string
	// Format is the format stored, Known the highest this server reads.
	Format, Known int
}

func (e *NewerFormatError) Error() string {
	what := "its manifest"
	if e.Pack != "" {
		what = "the descriptor of " + e.Pack
	}
	return fmt.Sprintf("repository %s was written by a newer Hetchy: %s has storage format %d, and this server reads up to %d; update this server",
		e.Repo, what, e.Format, e.Known)
}

// RecentlyRetired reports whether pack was retired from the list less than
// GCGrace before now.
func (m *Manifest) RecentlyRetired(pack string, now time.Time) bool {
	t, ok := m.Retired[pack]
	return ok && now.Sub(t) <= GCGrace
}

// Retire takes packs off the list, recording when, for the collector.
func (m *Manifest) Retire(packs []string, now time.Time) {
	if m.Retired == nil {
		m.Retired = map[string]time.Time{}
	}
	for _, p := range packs {
		m.Retired[p] = now
	}
	m.Packs = slices.DeleteFunc(m.Packs, func(p string) bool { return slices.Contains(packs, p) })
}

// ConfirmWindow is how long a refused force push may be confirmed by
// pushing it again.
const ConfirmWindow = time.Minute

// ConfirmKey names one pusher's one update of a ref: a confirmation applies
// to exactly that, so another pusher, or the same pusher from another
// starting point or to another commit, must confirm afresh.
func ConfirmKey(pusher, ref, old, new string) string {
	return pusher + "\x00" + ref + "\x00" + old + "\x00" + new
}

// Record is what one idempotent request did.
type Record struct {
	Ref    string    `json:"ref"`
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
}

// RecordTTL is how long idempotency records are kept. A retry after this
// long is treated as a new request.
const RecordTTL = 24 * time.Hour

// WriterTTL is how long writer ids are kept. It must exceed MaxUpdate, so a
// writer can always still find its own id.
const WriterTTL = time.Hour

// MaxUpdate is the request deadline: how long after its start (UpdateSince;
// for a push or commit, the moment before its pack upload began) an update
// may still write the manifest. Past it, the update gives up, so that
//   - its writer id cannot have expired (WriterTTL is longer), and
//   - it never lists a pack the garbage collector may consider old (GCGrace
//     is far longer): specs/hazards/NoWriterDeadline.cfg is what happens
//     without this.
const MaxUpdate = 10 * time.Minute

// GCGrace is how old an unlisted pack must be before garbage collection
// deletes it. It exceeds MaxUpdate by a wide margin, which absorbs clock
// skew between instances and the store and the time a manifest write takes
// to land after the deadline check.
const GCGrace = 2 * time.Hour

// MaxUpload bounds how long a pack's chunks may take to upload: a writer
// whose first chunk was written longer ago refuses to write the pack's
// descriptor, so its chunks stay unnamed. Garbage collection deletes chunks
// no descriptor names once they are older than GCGrace, which must exceed
// MaxUpload by a wide margin: a chunk old enough to be deleted can then no
// longer be named (the request deadline of specs/ManifestUpdate.tla;
// specs/hazards/NoRequestDeadline.cfg is what happens without it). It
// matches Cloud Run's longest request timeout.
const MaxUpload = time.Hour

// MaxAttempts bounds how many times Update retries after losing a race.
const MaxAttempts = 16

// ErrTooSlow is returned when an Update runs past MaxUpdate.
var ErrTooSlow = errors.New("manifest: update took too long")

// ErrContention is returned when Update loses MaxAttempts races in a row.
var ErrContention = errors.New("manifest: too many concurrent updates")

// Key is the object key of a repository's manifest.
func Key(repo string) string { return "repos/" + repo + "/manifest.json" }

// PackKey is the object key of a pack's index (ext "idx") or its descriptor
// (ext "chunks"); its data is in chunks (ChunkKey). Packs are immutable and
// named by their checksum and a random id.
func PackKey(repo, pack, ext string) string {
	return "repos/" + repo + "/packs/" + pack + "." + ext
}

// ChunkPrefix is the key prefix of every chunk of one upload (upload is the
// random id a pack's name ends with), or with upload empty, of every chunk
// of the repository.
func ChunkPrefix(repo, upload string) string {
	if upload == "" {
		return "repos/" + repo + "/chunks/"
	}
	return "repos/" + repo + "/chunks/" + upload + "/"
}

// ChunkKey is the object key of chunk n (from 0) of an upload.
func ChunkKey(repo, upload string, n int) string {
	return fmt.Sprintf("%s%06d", ChunkPrefix(repo, upload), n)
}

// Load reads a repository's manifest. A repository with no manifest yet
// reads as an empty one with a zero Version.
func Load(ctx context.Context, s store.Store, repo string) (*Manifest, store.Version, error) {
	m, ver, _, err := LoadBytes(ctx, s, repo)
	return m, ver, err
}

// LoadBytes is Load, also returning the manifest as stored (nil for one
// not yet written), for a reader to keep and Parse again while its version
// is current.
func LoadBytes(ctx context.Context, s store.Store, repo string) (*Manifest, store.Version, []byte, error) {
	b, obj, err := store.ReadAll(ctx, s, Key(repo))
	if errors.Is(err, store.ErrNotFound) {
		return empty(), "", nil, nil
	}
	if err != nil {
		return nil, "", nil, err
	}
	m, err := Parse(repo, b)
	if err != nil {
		return nil, "", nil, err
	}
	return m, obj.Version, b, nil
}

// Parse reads a repository's manifest from its stored bytes. It refuses one
// that records no storage format, or a newer one than this server knows
// (NewerFormatError); everything that reads or writes a repository parses
// its manifest first, so all of it is refused.
func Parse(repo string, b []byte) (*Manifest, error) {
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(b, &stored); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", repo, err)
	}
	m := empty()
	// The format says how to read the rest, so it is read first.
	if f, ok := stored["format"]; ok {
		if err := json.Unmarshal(f, &m.Format); err != nil {
			return nil, fmt.Errorf("manifest %s: format: %w", repo, err)
		}
	}
	switch {
	case m.Format < 1:
		return nil, fmt.Errorf("manifest %s: it records no storage format", repo)
	case m.Format > CurrentFormat:
		return nil, &NewerFormatError{Repo: repo, Format: m.Format, Known: CurrentFormat}
	}
	for name, field := range m.fields() {
		v, ok := stored[name]
		if !ok {
			continue
		}
		if err := json.Unmarshal(v, field); err != nil {
			return nil, fmt.Errorf("manifest %s: %s: %w", repo, name, err)
		}
		delete(stored, name)
	}
	m.unknown = stored
	if m.Refs == nil {
		m.Refs = map[string]string{}
	}
	return m, nil
}

// fields returns a pointer to each field this server knows, by its name in
// the stored manifest.
func (m *Manifest) fields() map[string]any {
	v := reflect.ValueOf(m).Elem()
	fields := map[string]any{}
	for i := range v.NumField() {
		if name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ","); name != "" {
			fields[name] = v.Field(i).Addr().Interface()
		}
	}
	return fields
}

// encode returns the manifest as it is stored: the fields this server knows,
// then the others, sorted by name, each value byte for byte as it was read.
// (Marshalled as part of the struct, a json.RawMessage would be compacted
// and escaped.)
func (m *Manifest) encode() ([]byte, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	b = b[:len(b)-1] // the closing brace; "format" is always before it
	for _, name := range slices.Sorted(maps.Keys(m.unknown)) {
		k, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		b = append(b, ',')
		b = append(b, k...)
		b = append(b, ':')
		b = append(b, m.unknown[name]...)
	}
	return append(b, '}'), nil
}

// Update applies fn to the repository's current manifest and writes the
// result with compare-and-swap, retrying with fresh state when another
// writer got there first. fn may be called more than once, each time on a
// fresh copy of the current manifest, and must decide from what it is given:
// a check such as "the branch is still at the commit the caller read" made
// inside fn is atomic with the write. If fn returns an error, nothing is
// written and Update returns that error.
//
// fn must also recognise a change it has already made — a ref update by the
// ref's old value, an API commit by its idempotency key — because a caller
// may send the same request twice and both may run at once
// (specs/hazards/NoIdempotencyCheck.cfg).
//
// now returns the current time; it stamps and expires records and enforces
// MaxUpdate.
func Update(ctx context.Context, s store.Store, repo string, now func() time.Time, fn func(*Manifest) error) (*Manifest, error) {
	return UpdateSince(ctx, s, repo, now(), now, fn)
}

// UpdateSince is Update with the request deadline (MaxUpdate) counted from
// start. A request that uploads a pack passes the time just before the
// upload began, so the pack can be listed only while it is young.
func UpdateSince(ctx context.Context, s store.Store, repo string, start time.Time, now func() time.Time, fn func(*Manifest) error) (*Manifest, error) {
	id := newWriterID()
	for range MaxAttempts {
		cur, ver, err := Load(ctx, s, repo)
		if err != nil {
			return nil, err
		}
		next := cur.clone()
		if err := fn(next); err != nil {
			return nil, err
		}
		t := now()
		if t.Sub(start) > MaxUpdate {
			return nil, ErrTooSlow
		}
		next.expire(t)
		if next.Writers == nil {
			next.Writers = map[string]time.Time{}
		}
		next.Writers[id] = t
		next.Format = CurrentFormat
		b, err := next.encode()
		if err != nil {
			return nil, err
		}
		cond := store.Condition{IfMatch: ver}
		if ver == "" {
			cond = store.Condition{IfAbsent: true}
		}
		_, err = s.Put(ctx, Key(repo), bytes.NewReader(b), cond)
		if err == nil {
			return next, nil
		}
		// The write may have landed even though we were told otherwise
		// (a retried request, a lost response). Look before retrying.
		after, _, lerr := Load(ctx, s, repo)
		var newer *NewerFormatError
		switch {
		case lerr == nil:
			if _, ok := after.Writers[id]; ok {
				return after, nil
			}
		case errors.As(lerr, &newer):
			// A newer server has written since. Whether this write landed
			// before it is not for this server to read, and no retry of
			// its own can succeed.
			return nil, lerr
		}
		if !errors.Is(err, store.ErrPrecondition) {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return nil, ErrContention
}

func empty() *Manifest {
	return &Manifest{Refs: map[string]string{}}
}

func (m *Manifest) clone() *Manifest {
	c := *m
	c.Refs = maps.Clone(m.Refs)
	if c.Refs == nil {
		c.Refs = map[string]string{}
	}
	c.Packs = slices.Clone(m.Packs)
	c.Idempotency = maps.Clone(m.Idempotency)
	c.Writers = maps.Clone(m.Writers)
	c.Confirmations = maps.Clone(m.Confirmations)
	c.Retired = maps.Clone(m.Retired)
	c.unknown = maps.Clone(m.unknown)
	return &c
}

func (m *Manifest) expire(now time.Time) {
	maps.DeleteFunc(m.Idempotency, func(_ string, r Record) bool { return now.Sub(r.At) > RecordTTL })
	maps.DeleteFunc(m.Writers, func(_ string, t time.Time) bool { return now.Sub(t) > WriterTTL })
	maps.DeleteFunc(m.Confirmations, func(_ string, t time.Time) bool { return now.Sub(t) > ConfirmWindow })
	if len(m.Idempotency) == 0 {
		m.Idempotency = nil
	}
	if len(m.Confirmations) == 0 {
		m.Confirmations = nil
	}
	// A retirement record is kept for the whole grace period, no less
	// (specs/hazards/PackRetire.PrunedEarly.cfg).
	maps.DeleteFunc(m.Retired, func(_ string, t time.Time) bool { return now.Sub(t) > GCGrace })
	if len(m.Retired) == 0 {
		m.Retired = nil
	}
}

// Confirm reports whether the update named by key was refused pending
// confirmation within ConfirmWindow before now, and if so uses the
// confirmation up. Called inside an Update, so the check and the use are
// one compare-and-swap with the update they allow.
func (m *Manifest) Confirm(key string, now time.Time) bool {
	t, ok := m.Confirmations[key]
	if !ok || now.Sub(t) > ConfirmWindow {
		return false
	}
	delete(m.Confirmations, key)
	return true
}

// AwaitConfirm records that the update named by key was refused, to be
// confirmed by being pushed again within ConfirmWindow.
func (m *Manifest) AwaitConfirm(key string, now time.Time) {
	if m.Confirmations == nil {
		m.Confirmations = map[string]time.Time{}
	}
	m.Confirmations[key] = now
}

func newWriterID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
