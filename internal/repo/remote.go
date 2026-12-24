package repo

import (
	"bufio"
	"compress/zlib"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
)

// Reading packs in place, from their chunks in the store: blocks fetched by
// ranged reads into a cache shared by every request, with each pack's
// descriptor and index loaded once. This is how snapshots read objects, and
// how a push is indexed without holding the pack.

// Objects in the store are read through the block cache in blocks of one
// of two sizes. Scattered reads (index lookups, single objects of a stored
// pack) take small blocks: on GCS a read costs tens of milliseconds and
// then about as long again per few megabytes, so a lookup that needs a
// few hundred bytes must not fetch megabytes, as each of a small fetch's
// hundreds of reads did when every block was large. Reading
// through (a push reading back its own pack) takes large ones.
const (
	smallBlock = 64 << 10
	largeBlock = 4 << 20
	// readBlock is the most a written object is held, to seed the cache.
	readBlock = largeBlock
)

// memCache is a least-recently-used cache bounded by the bytes its values
// hold. It is safe for concurrent use.
type memCache struct {
	max int64

	mu    sync.Mutex
	items map[string]*list.Element
	lru   list.List // of *memItem, most recently used first
	bytes int64
}

type memItem struct {
	key   string
	value any
	size  int64
}

func newMemCache(max int64) *memCache {
	return &memCache{max: max, items: map[string]*list.Element{}}
}

func (c *memCache) get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(e)
	return e.Value.(*memItem).value, true
}

// put keeps value under key, unless it is larger than the whole cache, and
// returns what the cache now holds there (an earlier value wins a race).
func (c *memCache) put(key string, value any, size int64) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		return e.Value.(*memItem).value
	}
	if size > c.max {
		return value
	}
	c.items[key] = c.lru.PushFront(&memItem{key, value, size})
	c.bytes += size
	for c.bytes > c.max {
		e := c.lru.Back()
		it := e.Value.(*memItem)
		c.lru.Remove(e)
		delete(c.items, it.key)
		c.bytes -= it.size
	}
	return value
}

// chunkReader reads a pack stored as chunks, all of one size but the last,
// through the Repos' block cache in blocks of bs bytes. It is safe for
// concurrent use.
//
// Reads that follow on from the last (a clone copying entries in pack
// order) fetch ahead, twice as far each time up to largeBlock, so reading
// through costs a round trip a few megabytes, as large blocks would, while
// scattered reads fetch one small block.
type chunkReader struct {
	ctx          context.Context
	repos        *Repos
	repo, upload string
	// sizes returns the lengths of the chunks readable so far.
	sizes func() []int64
	bs    int64

	mu       sync.Mutex
	frontier int64 // the furthest any read has reached
	ahead    int64 // how far the next read that follows on fetches ahead
}

// readahead returns how far ahead to fetch for a read at off of n bytes.
// A read follows on if it starts no more than largeBlock behind the
// furthest point read, nor more than a block past it: copying a clone's
// entries reads each one's header, then the entry again from its start,
// and steps back a little now and then, which must not count as a jump
// (counting such steps as jumps kept a clone at 64 KiB a round
// trip, 2 MB/s). Lookups scattered over a large pack still jump.
func (c *chunkReader) readahead(off, n int64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if off+largeBlock >= c.frontier && off <= c.frontier+c.bs {
		c.ahead = min(max(2*c.ahead, c.bs), largeBlock)
	} else {
		c.ahead = 0
	}
	if off+n > c.frontier || c.ahead == 0 {
		c.frontier = off + n
	}
	return c.ahead
}

func newChunkReader(ctx context.Context, r *Repos, repo, upload string, bs int64, sizes func() []int64) *chunkReader {
	return &chunkReader{ctx: ctx, repos: r, repo: repo, upload: upload, sizes: sizes, bs: bs}
}

func (c *chunkReader) ReadAt(p []byte, off int64) (int, error) {
	sizes := c.sizes()
	if len(sizes) == 0 || off < 0 {
		return 0, io.EOF
	}
	var total int64
	for _, s := range sizes {
		total += s
	}
	size := sizes[0]
	ahead := c.readahead(off, int64(len(p)))
	if total <= wholeBelow {
		ahead = total // a small pack: all of it on the first miss
	}
	n := 0
	for n < len(p) {
		o := off + int64(n)
		if o >= total {
			return n, io.EOF
		}
		chunk, in := o/size, o%size
		want := p[n:min(len(p), n+int(sizes[chunk]-in))]
		m, err := c.repos.readAt(c.ctx, manifest.ChunkKey(c.repo, c.upload, int(chunk)), sizes[chunk], c.bs, want, in, ahead)
		n += m
		if err != nil && err != io.EOF {
			return n, err
		}
	}
	return n, nil
}

func blockKey(key string, bs, b int64) string {
	return "block\x00" + key + "\x00" + strconv.FormatInt(bs, 10) + "\x00" + strconv.FormatInt(b, 10)
}

// readAt reads len(p) bytes at off of the stored object at key, size bytes
// long, through the block cache in blocks of bs bytes, fetching ahead
// bytes more if they are not cached. Blocks not cached are fetched
// together: each run of them in one ranged read, so a long read costs one
// round trip, not one a block. It returns io.EOF with fewer bytes at the
// object's end.
func (r *Repos) readAt(ctx context.Context, key string, size, bs int64, p []byte, off, ahead int64) (int, error) {
	if off < 0 || off >= size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), size)
	first, need := off/bs, (end-1)/bs
	cache := r.memCache()
	missing := false
	for b := first; b <= need && !missing; b++ {
		_, ok := cache.get(blockKey(key, bs, b))
		missing = !ok
	}
	// Read ahead only on a miss: fetching ahead whenever the window is not
	// all cached would make each read a round trip for its next few bytes.
	last := need
	if missing {
		last = (min(end+ahead, size) - 1) / bs
	}
	blocks := make([][]byte, last-first+1)
	for b := first; b <= last; b++ {
		if v, ok := cache.get(blockKey(key, bs, b)); ok {
			blocks[b-first] = v.([]byte)
		}
	}
	// Requests that need the same block at once (fetches walking the same
	// commits, on an instance just started) read it once: each missing
	// block is claimed, or, if another request is reading it, waited for.
	// A block another is reading that is only read ahead is left to it.
	claims := make([]*pendingBlock, len(blocks))
	waits := map[int64]*pendingBlock{}
	r.readingMu.Lock()
	if r.reading == nil {
		r.reading = map[string]*pendingBlock{}
	}
	for b := first; b <= last; b++ {
		if blocks[b-first] != nil {
			continue
		}
		k := blockKey(key, bs, b)
		if v, ok := cache.get(k); ok { // read by another since
			blocks[b-first] = v.([]byte)
			continue
		}
		if pb, ok := r.reading[k]; ok {
			if b <= need {
				waits[b] = pb
			}
			continue
		}
		pb := &pendingBlock{key: k, done: make(chan struct{})}
		r.reading[k] = pb
		claims[b-first] = pb
	}
	r.readingMu.Unlock()
	// Every claim is settled, read or not, so no request waits forever.
	defer func() {
		for _, pb := range claims {
			if pb != nil {
				r.settle(pb, nil, errReadAbandoned)
			}
		}
	}()
	for b := first; b <= last; {
		if claims[b-first] == nil {
			b++
			continue
		}
		run := b + 1
		for run <= last && claims[run-first] != nil {
			run++
		}
		start := b * bs
		data, err := r.fetch(ctx, key, start, min(run*bs, size)-start)
		if err != nil {
			return 0, err
		}
		for x := b; x < run; x++ {
			blk := data[(x-b)*bs : min((x-b+1)*bs, int64(len(data)))]
			blk = cache.put(blockKey(key, bs, x), blk, int64(len(blk))).([]byte)
			blocks[x-first] = blk
			r.settle(claims[x-first], blk, nil)
			claims[x-first] = nil
		}
		b = run
	}
	for b, pb := range waits {
		select {
		case <-pb.done:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		if pb.err == nil {
			blocks[b-first] = pb.blk
			continue
		}
		// Its reader failed or gave up: read it here.
		start := b * bs
		data, err := r.fetch(ctx, key, start, min(bs, size-start))
		if err != nil {
			return 0, err
		}
		blocks[b-first] = cache.put(blockKey(key, bs, b), data, int64(len(data))).([]byte)
	}
	n := 0
	for i, blk := range blocks {
		start := (first + int64(i)) * bs
		if start >= end {
			break // fetched ahead
		}
		n += copy(p[n:], blk[max(off, start)-start:min(end, start+int64(len(blk)))-start])
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// pendingBlock is a block being read from the store; requests that need it
// meanwhile wait for done, then take blk, or read it themselves on err.
type pendingBlock struct {
	key  string
	done chan struct{}
	blk  []byte
	err  error
}

var errReadAbandoned = errors.New("the read of this block was abandoned")

// settle ends a pending read with its block or error, for its waiters.
func (r *Repos) settle(pb *pendingBlock, blk []byte, err error) {
	r.readingMu.Lock()
	delete(r.reading, pb.key)
	r.readingMu.Unlock()
	pb.blk, pb.err = blk, err
	close(pb.done)
}

// block returns block b, of bs bytes, of the stored object at key, which
// is size bytes long, from the cache or the store.
func (r *Repos) block(ctx context.Context, key string, b, bs, size int64) ([]byte, error) {
	k := blockKey(key, bs, b)
	if v, ok := r.memCache().get(k); ok {
		return v.([]byte), nil
	}
	buf := make([]byte, min(bs, size-b*bs))
	if _, err := r.readAt(ctx, key, size, bs, buf, b*bs, 0); err != nil && err != io.EOF {
		return nil, err
	}
	if v, ok := r.memCache().get(k); ok {
		return v.([]byte), nil // the cached copy, not a second one
	}
	return buf, nil
}

// fetch reads length bytes at start of the stored object at key.
func (r *Repos) fetch(ctx context.Context, key string, start, length int64) ([]byte, error) {
	rc, err := r.Store.GetRange(ctx, key, start, length)
	if err != nil {
		return nil, &StoreError{fmt.Errorf("reading %s: %w", key, err)}
	}
	defer rc.Close()
	data := make([]byte, length)
	if _, err := io.ReadFull(rc, data); err != nil {
		return nil, &StoreError{fmt.Errorf("reading %s at %d: %w", key, start, err)}
	}
	return data, nil
}

// seedBlocks puts an object just written, held whole, into the block cache
// in blocks of bs, sparing the first read of it a round trip.
func (r *Repos) seedBlocks(key string, data []byte, bs int64) {
	cache := r.memCache()
	for b := int64(0); b*bs < int64(len(data)); b++ {
		block := data[b*bs : min(int64(len(data)), (b+1)*bs)]
		cache.put(blockKey(key, bs, b), block, int64(len(block)))
	}
}

// storedPack is what reading a stored pack needs, loaded once per instance
// (all immutable).
type storedPack struct {
	desc    *descriptor
	idx     *idxHead
	entries int64 // the entry list's length
	graph   *graphHead
}

// memory is a storedPack's memory, about.
func (sp *storedPack) memory() int64 { return 2048 + 128*int64(len(sp.desc.Chunks)) }

// storedPack returns a pack's descriptor and the head of its index, from
// the cache or the store.
func (r *Repos) storedPack(ctx context.Context, repo, pack string) (*storedPack, error) {
	key := "pack\x00" + repo + "\x00" + pack
	cache := r.memCache()
	if v, ok := cache.get(key); ok {
		return v.(*storedPack), nil
	}
	// A pack new to the manifest is wanted by every request that arrives
	// once it is there; they share one load.
	v, err := r.shared(ctx, key, func(ctx context.Context) (any, error) {
		if v, ok := cache.get(key); ok {
			return v, nil
		}
		d, err := r.loadDescriptor(ctx, repo, pack)
		if err != nil {
			return nil, err
		}
		sp, err := r.loadStoredPack(ctx, repo, pack, d)
		if err != nil {
			return nil, err
		}
		return cache.put(key, sp, sp.memory()), nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*storedPack), nil
}

// loadStoredPack reads and checks the headers of a pack's index and entry
// list.
func (r *Repos) loadStoredPack(ctx context.Context, repo, pack string, d *descriptor) (*storedPack, error) {
	f, err := d.objectFormat()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", pack, err)
	}
	idx, err := loadIdxHead(&objectReader{ctx, r, manifest.PackKey(repo, pack, "idx"), d.Index.Size, smallBlock}, d.Checksum, f)
	if err != nil {
		return nil, fmt.Errorf("index of %s: %w", pack, err)
	}
	count, err := loadEntryCount(&objectReader{ctx, r, manifest.PackKey(repo, pack, "entries"), d.Entries.Size, smallBlock}, d.Checksum, f)
	if err != nil {
		return nil, fmt.Errorf("entry list of %s: %w", pack, err)
	}
	if count != idx.count {
		return nil, fmt.Errorf("%s: index has %d entries, entry list %d", pack, idx.count, count)
	}
	sp := &storedPack{desc: d, idx: idx, entries: d.Entries.Size}
	// The graph's header in small blocks, as the index's: opening a pack
	// reads about a kilobyte of each, not a large block of the graph.
	head := &objectReader{ctx, r, manifest.PackKey(repo, pack, "graph"), d.Graph.Size, smallBlock}
	if sp.graph, err = loadGraphHead(head, d.Checksum, f); err != nil {
		return nil, fmt.Errorf("commit graph of %s: %w", pack, err)
	}
	if sp.graph.count > idx.count {
		return nil, fmt.Errorf("%s: commit graph has %d commits, the pack %d objects", pack, sp.graph.count, idx.count)
	}
	return sp, nil
}

// graphReader reads a pack's commit graph in large blocks: walks look up
// commits all over it, and on a fresh instance a graph of a few tens of
// megabytes is then a handful of reads, not one for each lookup.
func graphReader(ctx context.Context, r *Repos, repo, pack string, d *descriptor) *objectReader {
	return &objectReader{ctx, r, manifest.PackKey(repo, pack, "graph"), d.Graph.Size, largeBlock}
}

// readPack is a stored pack as one snapshot reads it.
type readPack struct {
	name   string
	format oid.Format
	sp     *storedPack
	// raw reads the pack's bytes, idx its index and entries its entry
	// list, through the shared block cache.
	raw     io.ReaderAt
	idx     *packIndex
	entries *entryList
	graph   *commitGraph
	// decoded caches the snapshot's decoded objects (delta bases among
	// them), shared by all its packs.
	decoded *memCache
}

// open returns the pack ready to read, sharing the snapshot's cache of
// decoded objects.
func (sp *storedPack) open(ctx context.Context, r *Repos, repo, pack string, f oid.Format, decoded *memCache) *readPack {
	// Snapshots read a stored pack scattered: lookups and single objects.
	raw := newChunkReader(ctx, r, repo, sp.desc.Upload, smallBlock, func() []int64 { return sp.desc.sizes })
	return &readPack{
		graph:   &commitGraph{sp.graph, graphReader(ctx, r, repo, pack, sp.desc)},
		name:    pack,
		format:  f,
		sp:      sp,
		raw:     &packFile{name: pack, r: raw, size: sp.desc.Size},
		idx:     &packIndex{sp.idx, &objectReader{ctx, r, manifest.PackKey(repo, pack, "idx"), sp.desc.Index.Size, smallBlock}},
		entries: &entryList{&objectReader{ctx, r, manifest.PackKey(repo, pack, "entries"), sp.entries, smallBlock}, sp.idx.count, sp.desc.Size, sp.idx.f},
		decoded: decoded,
	}
}

// decodedObject is an object's type and content, as the decoded-object
// cache keeps it.
type decodedObject struct {
	typ  plumbing.ObjectType
	data []byte
}

// object returns the type and content of the entry at off, resolving
// deltas from their bases: an offset delta's by its offset, a reference
// delta's through the index (packs are self-contained). No table from
// offsets to ids is needed.
func (p *readPack) object(off int64, depth int) (plumbing.ObjectType, []byte, error) {
	if depth > maxDeltaDepth {
		return 0, nil, fmt.Errorf("delta chain deeper than %d", maxDeltaDepth)
	}
	key := p.name + "\x00" + strconv.FormatInt(off, 10)
	if v, ok := p.decoded.get(key); ok {
		d := v.(*decodedObject)
		return d.typ, d.data, nil
	}
	e, err := readEntryHeader(p.raw, off, p.end(), p.format)
	if err != nil {
		return 0, nil, err
	}
	data, err := inflate(p.raw, off, e, e.size)
	if err != nil {
		return 0, nil, err
	}
	typ := e.typ
	if e.typ.IsDelta() {
		base := e.base
		if e.typ == plumbing.REFDeltaObject {
			var ok bool
			if base, ok, err = p.idx.findOffset(e.ref); err != nil {
				return 0, nil, err
			} else if !ok {
				return 0, nil, fmt.Errorf("delta at %d: base %s not in the pack", off, e.ref)
			}
		}
		baseTyp, baseData, err := p.object(base, depth+1)
		if err != nil {
			return 0, nil, err
		}
		if data, err = packfile.PatchDelta(baseData, data); err != nil {
			return 0, nil, fmt.Errorf("delta at %d: %w", off, err)
		}
		typ = baseTyp
	}
	p.decoded.put(key, &decodedObject{typ, data}, int64(len(data))+64)
	return typ, data, nil
}

// end is where the pack's entries end: at its trailing checksum.
func (p *readPack) end() int64 { return p.sp.desc.Size - int64(p.format.Size()) }

// inflate returns the first n bytes of the data of the entry at off of the
// pack r, whose header is e.
func inflate(r io.ReaderAt, off int64, e *entryHeader, n int64) ([]byte, error) {
	// Read the compressed bytes in large requests (one, for most objects):
	// each read of the pack fetches what it lacks in one round trip. The
	// entry's end is often only the pack's, so the buffer is sized by what
	// zlib can make of e.size bytes (at worst, stored blocks: 5 bytes per
	// 64 KiB, and 6 of its own); a buffer per read of the pack's remainder
	// held 4 MiB for every object a fetch's 32 tree reads were decoding.
	clen := e.end - off - e.hdr
	most := e.size + (e.size>>16+1)*5 + 6
	z, err := zlib.NewReader(bufio.NewReaderSize(io.NewSectionReader(r, off+e.hdr, clen), int(min(max(most, 16), clen, largeBlock))))
	if err != nil {
		return nil, fmt.Errorf("entry at %d: %w", off, err)
	}
	defer z.Close()
	data := make([]byte, n)
	if _, err := io.ReadFull(z, data); err != nil {
		return nil, fmt.Errorf("entry at %d: %w", off, err)
	}
	return data, nil
}

// size returns the size of the object at off, reading only the start of a
// delta (where its result size is).
func (p *readPack) size(off int64) (int64, error) {
	e, err := readEntryHeader(p.raw, off, p.end(), p.format)
	if err != nil {
		return 0, err
	}
	if !e.typ.IsDelta() {
		return e.size, nil
	}
	head, err := inflate(p.raw, off, e, min(e.size, 20))
	if err != nil {
		return 0, err
	}
	d := deltaHeader{head: head}
	_, result, err := d.sizes()
	return result, err
}

// spool is the pack a push is sending, as an io.ReadSeeker for the
// indexer: reading forward past what has arrived reads the request (and
// uploads it as chunks); seeking back reads what has arrived, from the
// chunk still in memory or from the store. The indexer reads the pack
// forward once, then seeks back to resolve deltas.
type spool struct {
	live io.Reader
	cw   *chunkWriter
	back *chunkReader
	pos  int64
}

func newSpool(live io.Reader, cw *chunkWriter) *spool {
	// The indexer reads its pack back through, in pack order.
	back := newChunkReader(cw.ctx, cw.repos, cw.repo, cw.upload, largeBlock, func() []int64 { return cw.sizes })
	return &spool{live: live, cw: cw, back: back}
}

func (s *spool) received() int64 { return s.cw.total + int64(len(s.cw.buf)) }

func (s *spool) Read(p []byte) (int, error) {
	switch {
	case s.pos == s.received():
		n, err := s.live.Read(p)
		if n > 0 {
			if _, werr := s.cw.Write(p[:n]); werr != nil {
				return 0, werr
			}
			s.pos += int64(n)
		}
		if err != nil && err != io.EOF {
			err = &ClientReadError{err}
		}
		return n, err
	case s.pos >= s.cw.total: // in the chunk not yet uploaded
		n := copy(p, s.cw.buf[s.pos-s.cw.total:])
		s.pos += int64(n)
		return n, nil
	default:
		n, err := s.back.ReadAt(p[:min(int64(len(p)), s.cw.total-s.pos)], s.pos)
		s.pos += int64(n)
		if errors.Is(err, io.EOF) && n > 0 {
			err = nil
		}
		return n, err
	}
}

func (s *spool) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += s.pos
	case io.SeekEnd:
		offset += s.received()
	}
	if offset < 0 || offset > s.received() {
		return s.pos, fmt.Errorf("seek to %d of %d bytes received", offset, s.received())
	}
	s.pos = offset
	return offset, nil
}

// ReadAt reads what has been received, at off: from the chunk still in
// memory or from the store. Once the whole pack has been received, any
// number of goroutines may call it at once (it moves no position, and
// nothing it reads changes): resolving deltas reads the pack this way.
func (s *spool) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("read at %d", off)
	}
	n := 0
	if off < s.cw.total {
		m, err := s.back.ReadAt(p[:min(int64(len(p)), s.cw.total-off)], off)
		n = m
		if err != nil && !(errors.Is(err, io.EOF) && n > 0) {
			return n, err
		}
		if off+int64(n) < s.cw.total && n < len(p) {
			return n, io.ErrUnexpectedEOF
		}
	}
	if n < len(p) {
		in := off + int64(n) - s.cw.total
		if in >= int64(len(s.cw.buf)) {
			return n, io.EOF
		}
		n += copy(p[n:], s.cw.buf[in:])
		if n < len(p) {
			return n, io.EOF
		}
	}
	return n, nil
}

// packFile is a stored pack's bytes, read at offsets.
type packFile struct {
	name string
	r    io.ReaderAt
	size int64
}

var errReadOnly = errors.New("read-only pack")

func (f *packFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.size {
		return 0, io.EOF
	}
	n, err := f.r.ReadAt(p[:min(int64(len(p)), f.size-off)], off)
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}

// objectStore is a snapshot's object database: exactly the packs its
// manifest lists, and any it wrote, read in place from the store. It is
// read-only.
type objectStore struct {
	mu    sync.RWMutex // guards packs; reading objects needs no lock
	packs []*readPack
}

// addPack adds a pack of the manifest, after those added before: the
// manifest lists packs newest first, and they are searched in that order.
func (o *objectStore) addPack(p *readPack) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.packs = append(o.packs, p)
}

// addWritten adds a pack written through the snapshot, before every other:
// it is the newest, so the objects a push or commit just wrote are found in
// its own small pack rather than after a fruitless search of a large one's
// index (a push of 200 commits onto ten million objects made 593
// such reads).
func (o *objectStore) addWritten(p *readPack) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.packs = append([]*readPack{p}, o.packs...)
}

// locate returns the pack holding h, its position among the snapshot's
// packs, and h's offset in it; or a nil pack, if none holds it.
func (o *objectStore) locate(h oid.ID) (*readPack, int, int64, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	for i, p := range o.packs {
		off, ok, err := p.idx.findOffset(h)
		if err != nil {
			return nil, -1, 0, err
		}
		if ok {
			return p, i, off, nil
		}
	}
	return nil, -1, 0, nil
}

// graphCommit returns the commit h from the first pack whose commit graph
// has it.
func (o *objectStore) graphCommit(h oid.ID) (*gitobj.Commit, bool, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	for _, p := range o.packs {
		rec, ok, err := p.graph.find(h)
		if err != nil {
			return nil, false, fmt.Errorf("commit graph of %s: %w", p.name, err)
		}
		if ok {
			return rec.commit(), true, nil
		}
	}
	return nil, false, nil
}

// object returns the type and content of the object h. The content may be
// shared with the decoded-object cache: it is read-only.
func (o *objectStore) object(h oid.ID) (plumbing.ObjectType, []byte, error) {
	p, _, off, err := o.locate(h)
	if err != nil {
		return 0, nil, err
	}
	if p == nil {
		return 0, nil, fmt.Errorf("%w: %s", ErrObjectNotFound, h)
	}
	typ, data, err := p.object(off, 0)
	if err != nil {
		return 0, nil, fmt.Errorf("object %s: %w", h, err)
	}
	return typ, data, nil
}

// has reports whether the snapshot holds h.
func (o *objectStore) has(h oid.ID) (bool, error) {
	p, _, _, err := o.locate(h)
	return p != nil, err
}

// objectSize returns the size of the object h, without inflating it.
func (o *objectStore) objectSize(h oid.ID) (int64, error) {
	p, _, off, err := o.locate(h)
	if err != nil {
		return 0, err
	}
	if p == nil {
		return 0, fmt.Errorf("%w: %s", ErrObjectNotFound, h)
	}
	return p.size(off)
}

// forEachID calls fn with the id of every object in the snapshot's packs.
func (o *objectStore) forEachID(fn func(oid.ID)) error {
	o.mu.RLock()
	packs := slices.Clone(o.packs)
	o.mu.RUnlock()
	for _, p := range packs {
		if err := p.idx.eachID(func(h oid.ID) error { fn(h); return nil }); err != nil {
			return err
		}
	}
	return nil
}
