// Package repo reads and changes Git repositories kept in a store.Store with
// the layout of docs/ARCHITECTURE.md.
//
// A Snapshot is a repository as one manifest version describes it: its refs,
// and an object database made of exactly the packs that manifest lists, read
// in place from their chunks in the store, in the repository's object format
// (internal/oid, internal/gitobj). Packs are
// immutable, so what is read of them (indexes, blocks of chunks) is cached in
// memory and shared by every request.
package repo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"golang.org/x/sync/singleflight"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
)

// ErrNotFound is returned for a repository that does not exist.
var ErrNotFound = errors.New("repository not found")

// ErrInvalidName is returned for a repository name that is not allowed.
var ErrInvalidName = errors.New("invalid repository name")

// Repos is a set of repositories in one store.
type Repos struct {
	Store store.Store
	// MemoryBytes is the instance's memory budget, which sizes every
	// other memory figure below that is left zero (see Sizes); zero
	// means no budget, and the fixed defaults.
	MemoryBytes int64
	// CacheMaxBytes bounds the memory cache of pack indexes and blocks of
	// chunks.
	CacheMaxBytes int64
	// ChunkSize is the size of the chunks packs are stored in.
	ChunkSize int
	// MaxObjectBytes is the largest object a pushed pack may hold.
	MaxObjectBytes int64
	// SpillBytes is the memory indexing a push holds before spilling its
	// per-object state to the store.
	SpillBytes int
	// AdmitWait is how long a request waits for memory before it is
	// refused as busy; zero means 30 seconds.
	AdmitWait time.Duration
	// DefaultObjectFormat is the object format of repositories created by
	// a commit, or a push, that names none; zero means SHA-256. (Git names
	// its format when pushing to Hetchy.)
	DefaultObjectFormat oid.Format
	// Now returns the time; nil means time.Now.
	Now func() time.Time

	cacheOnce   sync.Once
	cache       *memCache
	decodedOnce sync.Once
	decoded     *memCache
	admission   admission
	// loads lets requests that need the same thing loaded at the same
	// time share one load of it (see shared).
	loads singleflight.Group
	// reading holds the blocks being read from the store (see readAt).
	readingMu sync.Mutex
	reading   map[string]*pendingBlock
}

// shared runs load once for all the callers that ask for key while it
// runs: the first caller's load serves the rest. The load is not cancelled
// with any one caller's context, so a caller that gives up fails none of
// the others; each caller still stops waiting when its own context ends.
func (r *Repos) shared(ctx context.Context, key string, load func(context.Context) (any, error)) (any, error) {
	ch := r.loads.DoChan(key, func() (any, error) {
		return load(context.WithoutCancel(ctx))
	})
	select {
	case res := <-ch:
		return res.Val, res.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Sizes are the memory figures a Repos works with.
type Sizes struct {
	// Cache is the memory cache shared by all requests.
	Cache int64
	// Chunk is a pack's chunk size; a push holds one chunk.
	Chunk int64
	// MaxObject is the largest object a push may hold; resolving a delta
	// holds about three times it.
	MaxObject int64
	// Spill is what indexing a push holds before spilling.
	Spill int64
	// Bases is the delta bases indexing a push keeps.
	Bases int64
	// Decoded is the decoded objects (delta bases among them) kept for
	// all requests.
	Decoded int64
}

// DefaultCacheMaxBytes is the memory cache's size when neither it nor a
// memory budget is configured.
const DefaultCacheMaxBytes = 1 << 30

// Sizes returns the memory figures in force: those configured, and the
// rest shares of the memory budget, or without one the fixed defaults.
// The shares leave a budget's last quarter or so to the runtime and to
// concurrent requests:
//
//	cache 1/4, chunk 1/16, largest object 1/8 (3/8 while resolving a
//	delta), spill 1/16, delta bases 1/8, decoded objects 1/16
func (r *Repos) Sizes() Sizes {
	share := func(set int64, div, def int64) int64 {
		switch {
		case set > 0:
			return set
		case r.MemoryBytes > 0:
			return r.MemoryBytes / div
		}
		return def
	}
	return Sizes{
		Cache:     share(r.CacheMaxBytes, 4, DefaultCacheMaxBytes),
		Chunk:     share(int64(r.ChunkSize), 16, DefaultChunkSize),
		MaxObject: share(r.MaxObjectBytes, 8, DefaultMaxObjectBytes),
		Spill:     share(int64(r.SpillBytes), 16, DefaultSpillBytes),
		Bases:     share(0, 8, defaultBaseCacheBytes),
		Decoded:   share(0, 16, defaultDecodedBytes),
	}
}

func (r *Repos) memCache() *memCache {
	r.cacheOnce.Do(func() { r.cache = newMemCache(r.Sizes().Cache) })
	return r.cache
}

// defaultDecodedBytes bounds the decoded objects (delta bases among them)
// kept for all requests, without a memory budget.
const defaultDecodedBytes = 64 << 20

// decodedCache is the cache of decoded objects every snapshot shares:
// objects are immutable, and keyed by their stored pack's name (unique to
// its upload) and offset, so any request may reuse another's, and the
// memory they take does not grow with the number of requests.
func (r *Repos) decodedCache() *memCache {
	r.decodedOnce.Do(func() { r.decoded = newMemCache(r.Sizes().Decoded) })
	return r.decoded
}

// openParallel bounds how many packs' descriptors and indexes Open loads
// at once.
const openParallel = 16

func (r *Repos) maxObject() int64 { return r.Sizes().MaxObject }

func (r *Repos) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

var segment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidName reports whether name may name a repository: one to eight
// slash-separated segments of letters, digits, '.', '_' and '-', each
// starting with a letter or digit and none ending in ".git" or ".lock".
func ValidName(name string) bool {
	if len(name) == 0 || len(name) > 200 {
		return false
	}
	segs := strings.Split(name, "/")
	if len(segs) > 8 {
		return false
	}
	for _, s := range segs {
		if !segment.MatchString(s) || strings.HasSuffix(s, ".git") || strings.HasSuffix(s, ".lock") {
			return false
		}
	}
	return true
}

// Snapshot is a read-only view of one repository at one manifest version.
type Snapshot struct {
	Name     string
	Manifest *manifest.Manifest
	// Version is the manifest's store version; empty for a repository that
	// does not exist yet.
	Version store.Version
	// Format is the repository's object format.
	Format oid.Format
	// Storer reads the objects of exactly the packs the manifest lists
	// (and any pack written through this snapshot, read in place from the
	// store).
	Storer *objectStore

	repos   *Repos
	decoded *memCache
	// written holds the go-git names of packs written through WritePack.
	written []string
}

// Exists reports whether the repository has been created.
func (s *Snapshot) Exists() bool { return s.Version != "" }

// cachedManifest is a manifest as stored, at the version it was read.
type cachedManifest struct {
	ver  store.Version
	data []byte
}

// loadManifest reads a repository's manifest, revalidating the copy the
// instance read before rather than reading it again: on GCS a metadata
// read (Stat) is served faster than a data read, and between one request
// and the next (a fetch's two, a team's pulls) the manifest has usually
// not changed. A version names one content, so the copy is current while
// its version is; a new version, or none cached, is read in full.
func (r *Repos) loadManifest(ctx context.Context, name string) (*manifest.Manifest, store.Version, error) {
	key := "manifest\x00" + name
	v, ok := r.memCache().get(key)
	if !ok {
		return r.readManifest(ctx, name)
	}
	c := v.(*cachedManifest)
	o, err := r.Store.Stat(ctx, manifest.Key(name))
	if err != nil {
		return r.readManifest(ctx, name)
	}
	if o.Version != c.ver {
		// Requests that find the same change share one read of it. That
		// read began after a Stat saw o.Version, so it returns that
		// version or a later one: as new as this request, whose own Stat
		// saw o.Version, needs.
		v, err := r.shared(ctx, key+"\x00"+string(o.Version), func(ctx context.Context) (any, error) {
			if v, ok := r.memCache().get(key); ok && v.(*cachedManifest).ver == o.Version {
				return v, nil // read by a load that just finished
			}
			_, ver, data, err := manifest.LoadBytes(ctx, r.Store, name)
			if err != nil {
				return nil, err
			}
			c := &cachedManifest{ver, data}
			if data != nil {
				r.memCache().put(key, c, int64(len(data))+64)
			}
			return c, nil
		})
		if err != nil {
			return nil, "", err
		}
		c = v.(*cachedManifest)
		if c.data == nil {
			// Deleted since the Stat.
			return r.readManifest(ctx, name)
		}
	}
	// Each request parses its own copy, free to change it.
	m, err := manifest.Parse(name, c.data)
	return m, c.ver, err
}

// readManifest reads a repository's manifest from the store and caches it.
func (r *Repos) readManifest(ctx context.Context, name string) (*manifest.Manifest, store.Version, error) {
	m, ver, data, err := manifest.LoadBytes(ctx, r.Store, name)
	if err == nil && data != nil {
		r.memCache().put("manifest\x00"+name, &cachedManifest{ver, data}, int64(len(data))+64)
	}
	return m, ver, err
}

// Open reads a repository's current state. A repository that does not exist
// yet opens as an empty snapshot (Exists reports false).
func (r *Repos) Open(ctx context.Context, name string) (*Snapshot, error) {
	if !ValidName(name) {
		return nil, ErrInvalidName
	}
	m, ver, err := r.loadManifest(ctx, name)
	if err != nil {
		return nil, err
	}
	f, err := r.formatOf(m, ver != "")
	if err != nil {
		return nil, fmt.Errorf("repository %s: %w", name, err)
	}
	s := &Snapshot{
		Name: name, Manifest: m, Version: ver, Format: f, repos: r,
		Storer:  &objectStore{},
		decoded: r.decodedCache(),
	}
	// Packs not yet cached are loaded at once, not one after another; the
	// snapshot keeps the manifest's order.
	packs := make([]*storedPack, len(m.Packs))
	errs := make([]error, len(m.Packs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, openParallel)
	for i, p := range m.Packs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			packs[i], errs[i] = r.storedPack(ctx, name, p)
		}()
	}
	wg.Wait()
	for i, p := range m.Packs {
		if errs[i] != nil {
			return nil, fmt.Errorf("pack %s: %w", p, errs[i])
		}
		if f := packs[i].idx.f; f != s.Format {
			return nil, fmt.Errorf("pack %s is %s, in a %s repository", p, f, s.Format)
		}
		s.Storer.addPack(packs[i].open(ctx, r, name, p, s.Format, s.decoded))
	}
	return s, nil
}

// defaultFormat is the object format of a repository created without one
// named.
func (r *Repos) defaultFormat() oid.Format {
	if r.DefaultObjectFormat.Valid() {
		return r.DefaultObjectFormat
	}
	return oid.SHA256
}

// formatOf returns the object format of a repository whose manifest is m:
// the one it records, or for one not created yet, the deployment's
// default. An existing manifest must record one.
func (r *Repos) formatOf(m *manifest.Manifest, exists bool) (oid.Format, error) {
	switch {
	case m.ObjectFormat != "":
		return oid.ParseFormat(m.ObjectFormat)
	case exists:
		return 0, errors.New("its manifest records no object format")
	}
	return r.defaultFormat(), nil
}

// FormatMismatchError refuses a write in another object format than the
// repository's.
type FormatMismatchError struct {
	Repo, Want oid.Format
}

func (e *FormatMismatchError) Error() string {
	return fmt.Sprintf("this repository's object format is %s, not %s", e.Repo, e.Want)
}

// claimFormat records format f in a manifest being written: in a new one,
// as the repository's format; in an existing one, it must be the format
// already recorded (created concurrently in another format, the write is
// refused).
func claimFormat(m *manifest.Manifest, f oid.Format) error {
	recorded := m.ObjectFormat
	switch recorded {
	case "":
		m.ObjectFormat = f.String()
		return nil
	case f.String():
		return nil
	}
	rf, err := oid.ParseFormat(recorded)
	if err != nil {
		return err
	}
	return &FormatMismatchError{Repo: rf, Want: f}
}

// Close releases the snapshot. Nothing is held outside memory; it exists so
// callers need not know that.
func (s *Snapshot) Close() error { return nil }

// Ref returns a ref's target. A target the manifest records in another
// format than the repository's (which no write makes) reads as absent.
func (s *Snapshot) Ref(name string) (oid.ID, bool) {
	v, ok := s.Manifest.Refs[name]
	if !ok {
		return oid.ID{}, false
	}
	id, err := oid.Parse(s.Format, v)
	return id, err == nil
}

// Head returns the ref HEAD names and its target, if that ref exists.
func (s *Snapshot) Head() (target string, h oid.ID, ok bool) {
	target = s.Manifest.Head
	if target == "" {
		target = "refs/heads/main"
	}
	h, ok = s.Ref(target)
	return target, h, ok
}

// RefNames returns all ref names, sorted.
func (s *Snapshot) RefNames() []string {
	names := make([]string, 0, len(s.Manifest.Refs))
	for n := range s.Manifest.Refs {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Has reports whether the object is in the snapshot.
func (s *Snapshot) Has(h oid.ID) bool {
	ok, err := s.Storer.has(h)
	return ok && err == nil
}

// Peel follows annotated tags from h to the object they finally name. It
// returns h itself when h is not a tag.
func (s *Snapshot) Peel(h oid.ID) (oid.ID, error) {
	for range 16 {
		typ, data, err := s.Storer.object(h)
		if errors.Is(err, ErrObjectNotFound) || err == nil && typ != plumbing.TagObject {
			return h, nil
		}
		if err != nil {
			return h, err
		}
		t, err := gitobj.ParseTag(s.Format, data)
		if err != nil {
			return h, fmt.Errorf("tag %s: %w", h, err)
		}
		h = t.Target
	}
	return h, errors.New("tag chain too long")
}

// IsTag reports whether h is an annotated tag object.
func (s *Snapshot) IsTag(h oid.ID) bool {
	typ, _, err := s.Storer.object(h)
	return err == nil && typ == plumbing.TagObject
}

// gitPackName is a stored pack's name without the upload's unique suffix:
// "pack-<checksum>".
func gitPackName(stored string) string {
	if i := strings.LastIndexByte(stored, '-'); i > len("pack-") {
		return stored[:i]
	}
	return stored
}

// WritePack indexes a pack read from r, uploads it under a name of its own,
// "pack-<checksum>-<upload>", and adds it to this snapshot so its objects
// can be read. It returns that name, which a manifest update must list for
// the objects to become part of the repository, and the time just before
// the pack's descriptor was written: the update must be made with
// manifest.UpdateSince from that time, so the pack is listed only while it
// is younger than the request deadline and garbage collection cannot have
// judged it old (specs/ManifestUpdate.tla).
//
// The pack is uploaded in chunks as it is read (manifest.ChunkKey), then
// its index, then its descriptor, which names the chunks and makes the pack
// whole. Every upload gets a new random id, never reusing an object already
// in the store: an earlier, identical, unlisted upload may be old enough to
// be collected at any moment.
func (s *Snapshot) WritePack(ctx context.Context, r io.Reader) (string, time.Time, error) {
	// Refused if identical to a pack the snapshot already has.
	stored, start, d, err := s.repos.storePack(ctx, s.Name, s.Format, s.repos.Sizes(), r, func(local string) bool {
		return slices.ContainsFunc(s.Manifest.Packs, func(p string) bool { return gitPackName(p) == local }) ||
			slices.Contains(s.written, local)
	})
	if err != nil {
		return "", time.Time{}, err
	}
	s.written = append(s.written, gitPackName(stored))
	// Read it in place, as any snapshot will.
	sp, err := s.repos.loadStoredPack(ctx, s.Name, stored, d)
	if err != nil {
		return "", time.Time{}, err
	}
	sp = s.repos.memCache().put("pack\x00"+s.Name+"\x00"+stored, sp, sp.memory()).(*storedPack)
	s.Storer.addWritten(sp.open(ctx, s.repos, s.Name, stored, s.Format, s.decoded))
	return stored, start, nil
}

// storePack is what WritePack does to the store: it uploads the pack read
// from in under a new name, which it returns with the time just before the
// descriptor was written, and the descriptor. If have, given the name Git
// would give the pack, says it is held already, the upload is undone and
// the error is errSamePack.
func (r *Repos) storePack(ctx context.Context, name string, f oid.Format, sz Sizes, in io.Reader, have func(string) bool) (string, time.Time, *descriptor, error) {
	cw := &chunkWriter{ctx: ctx, repos: r, repo: name, upload: randomSuffix()}
	set := newSpillSet(ctx, r, name)
	defer set.remove()
	x, err := index(newSpool(in, cw), f, sz, set, progressFrom(ctx))
	if err != nil {
		cw.discard()
		return "", time.Time{}, nil, err
	}
	local := "pack-" + x.checksum.String()
	if have != nil && have(local) {
		cw.discard()
		return "", time.Time{}, nil, errSamePack
	}
	stored := local + "-" + cw.upload
	start := r.now()
	d, err := cw.finish(stored, x)
	if err != nil {
		cw.discard()
		return "", time.Time{}, nil, err
	}
	return stored, start, d, nil
}

// index reads a pack from r, which must be the pack alone, and indexes it
// (indexPack: forward once, then over the entries again, resolving
// deltas), spilling to set and telling prog how it goes.
//
// The input is read to its end before any progress is told: anything
// after the pack is refused (chunkWriter.finish checks the last bytes
// received), and over HTTP/1.1 a request's body may become unreadable once
// the response, which progress starts, has begun.
func index(r packInput, f oid.Format, sz Sizes, set *spillSet, prog Progress) (*indexed, error) {
	x, err := indexPack(r, f, sz, set, prog, func() error {
		if _, err := r.Seek(0, io.SeekEnd); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, r)
		return err
	})
	var after *afterScanError
	if errors.As(err, &after) {
		return nil, after.err // the spool's, already classified
	}
	if err != nil {
		return nil, badPack(err)
	}
	return x, nil
}

func randomSuffix() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

var errSamePack = errors.New("pack already present")
