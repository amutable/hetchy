package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
)

// DefaultChunkSize is the size of a pack's chunks when none is configured.
const DefaultChunkSize = 64 << 20

// descriptorFormat is the format of the descriptors this server writes, and
// the only one it reads.
const descriptorFormat = 1

// descriptor is a chunked pack's descriptor, stored at
// manifest.PackKey(repo, pack, "chunks") and written after every chunk, the
// pack's index and its entry list: a descriptor in the store means the
// whole pack is.
type descriptor struct {
	// Format is descriptorFormat.
	Format int `json:"format"`
	// ObjectFormat is the pack's object format, as Git names it ("sha1"
	// or "sha256").
	ObjectFormat string `json:"objectFormat"`
	// Checksum is the pack's trailing checksum (its format's hash), in
	// hex, and Upload the random id of the upload, which names the chunks'
	// prefix (manifest.ChunkPrefix). They make the pack's name.
	Checksum string `json:"checksum"`
	Upload   string `json:"upload"`
	// Size is the pack's length in bytes: its chunks' together.
	Size int64 `json:"size"`
	// Chunks are the pack's chunks, in order.
	Chunks []storedFile `json:"chunks"`
	// Index, Entries and Graph are the pack's index ("idx"), entry list
	// ("entries") and commit graph ("graph"), which are read in place.
	Index   storedFile `json:"index"`
	Entries storedFile `json:"entries"`
	Graph   storedFile `json:"graph"`

	// sizes holds each chunk's length, for readers.
	sizes []int64
}

// storedFile describes an object a descriptor names: its length, and the
// SHA-256 of its bytes in hex, by which damage in the store can be found and
// laid to the object it is in. Reading does not check it.
type storedFile struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func (f storedFile) valid() bool {
	b, err := hex.DecodeString(f.SHA256)
	return f.Size > 0 && err == nil && len(b) == sha256.Size
}

// objectFormat returns the pack's object format.
func (d *descriptor) objectFormat() (oid.Format, error) {
	return oid.ParseFormat(d.ObjectFormat)
}

func (r *Repos) chunkSize() int { return int(r.Sizes().Chunk) }

// chunkWriter uploads what is written to it as the chunks of one upload,
// holding at most one chunk in memory.
type chunkWriter struct {
	ctx          context.Context
	repos        *Repos
	repo, upload string
	buf          []byte
	chunks       []storedFile
	sizes        []int64 // each chunk's length
	total        int64
	// tail holds the last bytes written, as many as the longest checksum:
	// a whole pack ends in its checksum.
	tail []byte
	// started is the time just before the first chunk's upload began.
	started time.Time
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	const keep = oid.MaxSize
	if len(p) >= keep {
		w.tail = append(w.tail[:0], p[len(p)-keep:]...)
	} else if w.tail = append(w.tail, p...); len(w.tail) > keep {
		w.tail = append(w.tail[:0], w.tail[len(w.tail)-keep:]...)
	}
	n := len(p)
	size := w.repos.chunkSize()
	for len(p) > 0 {
		k := min(len(p), size-len(w.buf))
		w.buf = append(w.buf, p[:k]...)
		p = p[k:]
		if len(w.buf) == size {
			if err := w.flush(); err != nil {
				return n - len(p) - k, err
			}
		}
	}
	return n, nil
}

// flush uploads the buffered bytes, if any, as the next chunk.
func (w *chunkWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	if w.started.IsZero() {
		w.started = w.repos.now()
	}
	key := manifest.ChunkKey(w.repo, w.upload, len(w.sizes))
	_, err := w.repos.Store.Put(w.ctx, key, bytes.NewReader(w.buf), store.Condition{IfAbsent: true})
	// IfAbsent on a fresh random id cannot meet an old object; a
	// precondition failure is a retry of our own write.
	if err != nil && !errors.Is(err, store.ErrPrecondition) {
		return &StoreError{fmt.Errorf("storing chunk %d: %w", len(w.sizes), err)}
	}
	sum := sha256.Sum256(w.buf)
	w.chunks = append(w.chunks, storedFile{int64(len(w.buf)), hex.EncodeToString(sum[:])})
	w.sizes = append(w.sizes, int64(len(w.buf)))
	w.total += int64(len(w.buf))
	w.buf = w.buf[:0]
	return nil
}

// discard deletes the chunks uploaded so far, for an upload that will never
// be named. Failures are left to garbage collection.
func (w *chunkWriter) discard() {
	for i := range w.sizes {
		w.repos.Store.Delete(context.WithoutCancel(w.ctx), manifest.ChunkKey(w.repo, w.upload, i))
	}
}

// ErrUploadTooSlow is returned for a pack whose chunks took longer than
// manifest.MaxUpload to upload.
var ErrUploadTooSlow = errors.New("pack upload took too long")

// finish uploads the last chunk, then the pack's index and entry list
// (entries, in pack order), and last its descriptor, naming the pack
// stored, and returns the descriptor. The bytes written must be exactly one
// pack, ending in checksum: anything after the pack is refused.
func (w *chunkWriter) finish(stored string, x *indexed) (*descriptor, error) {
	checksum := x.checksum
	if !bytes.HasSuffix(w.tail, checksum.Raw()) {
		return nil, &BadPackError{errors.New("data after the end of the pack")}
	}
	if err := w.flush(); err != nil {
		return nil, err
	}
	if w.repos.now().Sub(w.started) > manifest.MaxUpload {
		return nil, ErrUploadTooSlow
	}
	d := &descriptor{
		Format: descriptorFormat, Upload: w.upload, Size: w.total, ObjectFormat: checksum.Format().String(),
		Checksum: checksum.String(), Chunks: slices.Clone(w.chunks), sizes: slices.Clone(w.sizes),
	}
	var err error
	d.Index, err = w.putStreamed(manifest.PackKey(w.repo, stored, "idx"), x.writeIdx)
	var dup *DuplicateObjectError
	if errors.As(err, &dup) {
		return nil, &BadPackError{dup}
	}
	if err != nil {
		return nil, err
	}
	if d.Entries, err = w.putStreamed(manifest.PackKey(w.repo, stored, "entries"), x.writeEntries); err != nil {
		return nil, err
	}
	if d.Graph, err = w.putStreamed(manifest.PackKey(w.repo, stored, "graph"), x.writeGraph); err != nil {
		return nil, err
	}
	b, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	return d, putFresh(w.ctx, w.repos.Store, manifest.PackKey(w.repo, stored, "chunks"), bytes.NewReader(b))
}

// putStreamed uploads what write writes as the object at key, a key no one
// else uses, and describes it. An object of up to one block is held
// and seeded into the block cache, since it is about to be read. An error
// of write's own is returned as it is.
func (w *chunkWriter) putStreamed(key string, write func(io.Writer) error) (storedFile, error) {
	pr, pw := io.Pipe()
	small := &bytes.Buffer{}
	werr := make(chan error, 1)
	go func() {
		err := write(&holdWriter{pw, small})
		werr <- err
		pw.CloseWithError(err)
	}()
	sum := sha256.New()
	counted := &countReader{r: io.TeeReader(pr, sum)}
	err := putFresh(w.ctx, w.repos.Store, key, counted)
	pr.CloseWithError(errUploadEnded)
	if e := <-werr; e != nil && !errors.Is(e, errUploadEnded) {
		return storedFile{}, e
	}
	if err != nil {
		return storedFile{}, err
	}
	if small.Len() > 0 && int64(small.Len()) == counted.n {
		w.repos.seedBlocks(key, small.Bytes(), smallBlock) // read scattered, as an index is
	}
	return storedFile{counted.n, hex.EncodeToString(sum.Sum(nil))}, nil
}

var errUploadEnded = errors.New("upload ended")

// holdWriter writes to w, and holds what is written in buf until it grows
// past one block, when it gives up holding.
type holdWriter struct {
	w   io.Writer
	buf *bytes.Buffer
}

func (h *holdWriter) Write(p []byte) (int, error) {
	if h.buf != nil {
		if h.buf.Len()+len(p) > readBlock {
			h.buf.Reset()
			h.buf = nil
		} else {
			h.buf.Write(p)
		}
	}
	return h.w.Write(p)
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// putFresh writes an object under a key no one else uses.
func putFresh(ctx context.Context, s store.Store, key string, r io.Reader) error {
	_, err := s.Put(ctx, key, r, store.Condition{IfAbsent: true})
	if err != nil && !errors.Is(err, store.ErrPrecondition) {
		return &StoreError{fmt.Errorf("storing %s: %w", key, err)}
	}
	return nil
}

// DamagedError is a descriptor that is there but cannot be a pack's.
type DamagedError struct {
	Pack string
	Err  error
}

func (e *DamagedError) Error() string { return fmt.Sprintf("descriptor of %s: %v", e.Pack, e.Err) }
func (e *DamagedError) Unwrap() error { return e.Err }

// loadDescriptor reads a chunked pack's descriptor. One in a newer format
// than this server knows is a manifest.NewerFormatError; one that is not a
// descriptor of that pack is a DamagedError.
func (r *Repos) loadDescriptor(ctx context.Context, repo, pack string) (*descriptor, error) {
	b, _, err := store.ReadAll(ctx, r.Store, manifest.PackKey(repo, pack, "chunks"))
	if err != nil {
		return nil, err
	}
	// The format says how to read the rest, so it is read first.
	var v struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, &DamagedError{pack, err}
	}
	if v.Format > descriptorFormat {
		return nil, &manifest.NewerFormatError{Repo: repo, Pack: pack, Format: v.Format, Known: descriptorFormat}
	}
	if v.Format != descriptorFormat {
		return nil, &DamagedError{pack, fmt.Errorf("it records no format this server knows (%d)", v.Format)}
	}
	var d descriptor
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, &DamagedError{pack, err}
	}
	if _, err := d.objectFormat(); err != nil {
		return nil, &DamagedError{pack, err}
	}
	if pack != "pack-"+d.Checksum+"-"+d.Upload {
		return nil, &DamagedError{pack, fmt.Errorf("it is of upload %s of pack %s", d.Upload, d.Checksum)}
	}
	for what, f := range map[string]storedFile{"index": d.Index, "entry list": d.Entries, "commit graph": d.Graph} {
		if !f.valid() {
			return nil, &DamagedError{pack, fmt.Errorf("it does not describe the pack's %s", what)}
		}
	}
	// Chunks are all of one size but the last, which readers rely on.
	var total int64
	first := int64(0)
	for i, c := range d.Chunks {
		if i == 0 {
			first = c.Size
		}
		if !c.valid() || c.Size > first || (i < len(d.Chunks)-1 && c.Size != first) {
			return nil, &DamagedError{pack, fmt.Errorf("chunk %d is %d bytes, SHA-256 %q", i, c.Size, c.SHA256)}
		}
		total += c.Size
		d.sizes = append(d.sizes, c.Size)
	}
	if total != d.Size {
		return nil, &DamagedError{pack, fmt.Errorf("the chunks total %d bytes, not %d", total, d.Size)}
	}
	return &d, nil
}
