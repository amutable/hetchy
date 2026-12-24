package repo

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/dirstore"
)

// Checking and rebuilding a stored repository, with no server needed.
//
// A pack's chunks are the bytes Git sent, and end in a checksum of them all;
// everything else stored of the pack (its descriptor, index, entry list and
// commit graph) can be made again from them. So checking a pack is indexing
// it again, as when it was pushed, and comparing the result with what is
// stored, byte for byte; and rebuilding one is storing its bytes again, as a
// new pack, which then takes the old one's place in the manifest as a
// consolidated pack does (specs/PackRetire.tla). Only the manifest cannot be
// made again: nothing else says where the refs point.

// Problem is something wrong with a stored repository.
type Problem struct {
	// Object is what it is wrong with: a key in the store, or a ref.
	Object  string `json:"object"`
	Problem string `json:"problem"`
	// Rebuildable says Rebuild can repair it, and Rebuilt that it has.
	Rebuildable bool `json:"rebuildable"`
	Rebuilt     bool `json:"rebuilt,omitempty"`
}

// CheckReport is what Check or Rebuild found in one repository.
type CheckReport struct {
	Repo string `json:"repo"`
	// OK says nothing is wrong, or nothing any more.
	OK bool `json:"ok"`
	// Packs, Objects and Refs count what was checked. An object in two
	// packs counts twice.
	Packs    int       `json:"packs"`
	Objects  int64     `json:"objects"`
	Refs     int       `json:"refs"`
	Problems []Problem `json:"problems"`
}

// maxHistoryProblems bounds how many missing commits and trees are listed:
// one missing pack can take thousands with it.
const maxHistoryProblems = 20

// Check verifies a repository as it is stored: that every chunk is there
// with the bytes its descriptor records, that every pack is whole, that its
// descriptor, index, entry list and commit graph are exactly those its bytes
// give, and that every ref names an object, with every commit of its
// history, and each one's root tree, there. It writes nothing to the store.
//
// (It does not look for every file and directory a tree names: `git fsck`
// does, on what Export writes.)
//
// An error means the check could not be made: the store failed, or the
// repository is not there or in a newer format.
func (r *Repos) Check(ctx context.Context, name string) (*CheckReport, error) {
	return r.check(ctx, name, false)
}

// Rebuild is Check, and stores again each pack whose bytes are whole but
// whose descriptor, index, entry list or commit graph is missing or wrong.
// It may run while the repository is in use.
func (r *Repos) Rebuild(ctx context.Context, name string) (*CheckReport, error) {
	return r.check(ctx, name, true)
}

func (r *Repos) check(ctx context.Context, name string, rebuild bool) (*CheckReport, error) {
	m, f, err := r.stored(ctx, name)
	if err != nil {
		return nil, err
	}
	// What indexing a large pack spills goes to the local disk, not to the
	// store being checked, which it may not even be allowed to write.
	dir, err := os.MkdirTemp("", "hetchy-check-*")
	if err != nil {
		return nil, fmt.Errorf("checking needs a directory for temporary files: %w", err)
	}
	defer os.RemoveAll(dir)
	ds, err := dirstore.New(dir)
	if err != nil {
		return nil, err
	}
	scratch := &Repos{Store: ds, MemoryBytes: r.MemoryBytes}

	rep := &CheckReport{Repo: name, Packs: len(m.Packs), Refs: len(m.Refs), Problems: []Problem{}}
	readable := true
	for _, pack := range m.Packs {
		c := &packCheck{repos: r, scratch: scratch, ctx: ctx, repo: name, pack: pack, format: f}
		if err := c.run(); err != nil {
			return nil, err
		}
		rep.Objects += c.objects
		if len(c.problems) > 0 && c.whole && rebuild {
			if err := c.rebuild(); err != nil {
				return nil, err
			}
			for i := range c.problems {
				c.problems[i].Rebuilt = true
			}
		} else if len(c.problems) > 0 {
			readable = false
		}
		rep.Problems = append(rep.Problems, c.problems...)
	}
	if readable {
		ps, err := r.checkRefs(ctx, name)
		if err != nil {
			return nil, err
		}
		rep.Problems = append(rep.Problems, ps...)
	} else {
		rep.Problems = append(rep.Problems, Problem{
			Object: manifest.Key(name), Problem: "its refs and history were not checked, as not every pack can be read"})
	}
	rep.OK = !slices.ContainsFunc(rep.Problems, func(p Problem) bool { return !p.Rebuilt })
	return rep, nil
}

// stored returns the manifest of a repository that exists, and its object
// format.
func (r *Repos) stored(ctx context.Context, name string) (*manifest.Manifest, oid.Format, error) {
	if !ValidName(name) {
		return nil, 0, ErrInvalidName
	}
	m, ver, err := manifest.Load(ctx, r.Store, name)
	if err != nil {
		return nil, 0, err
	}
	if ver == "" {
		return nil, 0, fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	f, err := r.formatOf(m, true)
	if err != nil {
		return nil, 0, fmt.Errorf("repository %s: %w", name, err)
	}
	return m, f, nil
}

// packCheck checks one pack.
type packCheck struct {
	repos, scratch *Repos
	ctx            context.Context
	repo, pack     string
	format         oid.Format

	objects  int64
	problems []Problem
	// whole says the pack's bytes are all there and hold together, so that
	// everything else can be made from them.
	whole bool
	input *storedInput
}

func (c *packCheck) key(ext string) string { return manifest.PackKey(c.repo, c.pack, ext) }

// sizes are the memory figures to index the pack with: no limit on an
// object's size, as each was within that of the server that took it.
func (c *packCheck) sizes() Sizes {
	sz := c.repos.Sizes()
	sz.MaxObject = 1 << 40
	return sz
}

// problem records one that rebuilding repairs, if the pack turns out whole.
func (c *packCheck) problem(object, format string, args ...any) {
	c.problems = append(c.problems, Problem{Object: object, Problem: fmt.Sprintf(format, args...), Rebuildable: true})
}

// lost records one that nothing here repairs, and that all the pack's
// others then cannot be either.
func (c *packCheck) lost(object, format string, args ...any) {
	c.problem(object, format, args...)
	for i := range c.problems {
		c.problems[i].Rebuildable = false
	}
}

func (c *packCheck) run() error {
	checksum, upload, ok := splitPackName(c.pack)
	if !ok || len(checksum) != c.format.HexSize() {
		c.lost(manifest.Key(c.repo), "it lists %q, which is not the name of a %s pack", c.pack, c.format)
		return nil
	}
	d, err := c.repos.loadDescriptor(c.ctx, c.repo, c.pack)
	var damaged *DamagedError
	switch {
	case errors.Is(err, store.ErrNotFound):
		c.problem(c.key("chunks"), "it is missing")
	case errors.As(err, &damaged):
		c.problem(c.key("chunks"), "%v", damaged.Err)
	case err != nil:
		return err
	}

	// The chunks there are, which must be the ones there were.
	sizes, err := c.repos.chunkSizes(c.ctx, c.repo, upload)
	if err != nil {
		return err
	}
	want := len(sizes)
	if d != nil {
		want = len(d.Chunks)
	}
	missing := want == 0
	for i := range max(want, len(sizes)) {
		if i >= len(sizes) || sizes[i] < 0 {
			c.lost(manifest.ChunkKey(c.repo, upload, i), "it is missing")
			missing = true
		}
	}
	if want == 0 {
		c.lost(manifest.ChunkPrefix(c.repo, upload), "the pack has no chunks")
	}
	if missing {
		return nil
	}

	// Index the pack again.
	c.input = newStoredInput(c.ctx, c.repos, c.repo, upload, sizes)
	defer c.input.Close()
	set := newSpillSet(c.ctx, c.scratch, c.repo)
	defer set.remove()
	x, err := index(c.input, c.format, c.sizes(), set, progressFrom(c.ctx))
	if rerr := c.input.drain(); rerr != nil {
		return rerr
	}
	var se *StoreError
	if errors.As(err, &se) || c.ctx.Err() != nil {
		return cmpErr(c.ctx.Err(), err)
	}
	if err == nil && (x.checksum.String() != checksum || !bytes.HasSuffix(c.input.tail, x.checksum.Raw())) {
		err = fmt.Errorf("the pack stored is %s", x.checksum)
	}
	if err != nil {
		blamed := false
		for i, got := range c.input.files {
			if d != nil && i < len(d.Chunks) && got != d.Chunks[i] {
				c.lost(manifest.ChunkKey(c.repo, upload, i), "its bytes are not those stored: %s", differs(got, d.Chunks[i]))
				blamed = true
			}
		}
		if !blamed {
			c.lost(manifest.ChunkPrefix(c.repo, upload), "the pack is damaged: %v", err)
		}
		return nil
	}
	c.objects = x.count

	// The bytes are the pack's, so anything that disagrees with them is
	// what is wrong.
	files := map[string]storedFile{}
	for _, side := range []struct {
		ext, what string
		write     func(io.Writer) error
	}{{"idx", "index", x.writeIdx}, {"entries", "entry list", x.writeEntries}, {"graph", "commit graph", x.writeGraph}} {
		got, wrong, err := c.repos.compareStored(c.ctx, c.key(side.ext), side.write)
		var dup *DuplicateObjectError
		if errors.As(err, &dup) {
			c.lost(manifest.ChunkPrefix(c.repo, upload), "the pack is damaged: %v", dup)
			return nil
		}
		if err != nil {
			return err
		}
		if wrong != "" {
			c.problem(c.key(side.ext), "%s", wrong)
		}
		files[side.ext] = got
	}
	if d != nil && (!slices.Equal(d.Chunks, c.input.files) ||
		d.Index != files["idx"] || d.Entries != files["entries"] || d.Graph != files["graph"]) {
		c.problem(c.key("chunks"), "it does not describe the pack stored")
	}
	c.whole = true
	return nil
}

// rebuild stores the pack again and puts it in the old one's place.
func (c *packCheck) rebuild() error {
	in := newStoredInput(c.ctx, c.repos, c.repo, c.input.upload, c.input.sizes)
	defer in.Close()
	stored, start, _, err := c.repos.storePack(c.ctx, c.repo, c.format, c.sizes(), in, nil)
	if err != nil {
		return fmt.Errorf("storing %s again: %w", c.pack, err)
	}
	r := c.repos
	_, err = manifest.UpdateSince(c.ctx, r.Store, c.repo, start, r.now, func(m *manifest.Manifest) error {
		if !slices.Contains(m.Packs, c.pack) {
			return errPacksChanged
		}
		packs := placeMerged(m.Packs, []string{c.pack}, stored)
		m.Retire([]string{c.pack}, r.now())
		m.Packs = packs
		return nil
	})
	if errors.Is(err, errPacksChanged) {
		return fmt.Errorf("%s left the repository while it was being rebuilt; run this again", c.pack)
	}
	return err
}

// checkRefs checks that what the refs name is there, and all the history
// behind it.
func (r *Repos) checkRefs(ctx context.Context, name string) ([]Problem, error) {
	snap, err := r.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	var problems []Problem
	add := func(object, format string, args ...any) {
		problems = append(problems, Problem{Object: object, Problem: fmt.Sprintf(format, args...)})
	}
	type need struct {
		id   oid.ID
		from string // what names it
	}
	var commits []need
	for _, ref := range snap.RefNames() {
		id, ok := snap.Ref(ref)
		if !ok {
			add(ref, "it names %q, which is not a %s object id", snap.Manifest.Refs[ref], snap.Format)
			continue
		}
		typ, _, err := snap.object(id)
		for range 16 { // through annotated tags
			if err != nil || typ != plumbing.TagObject {
				break
			}
			t, terr := snap.tag(id)
			if terr != nil {
				err = terr
				break
			}
			id = t.Target
			typ, _, err = snap.object(id)
		}
		switch {
		case errors.Is(err, ErrObjectNotFound):
			add(ref, "object %s, which it leads to, is missing", id)
		case err != nil:
			return nil, err
		case typ == plumbing.CommitObject:
			commits = append(commits, need{id, ref})
		}
	}
	seen := map[oid.ID]bool{}
	n := 0
	for len(commits) > 0 {
		w := commits[len(commits)-1]
		commits = commits[:len(commits)-1]
		if seen[w.id] {
			continue
		}
		seen[w.id] = true
		c, err := snap.commit(w.id)
		if err == nil {
			for _, p := range c.Parents {
				commits = append(commits, need{p, "commit " + w.id.String()})
			}
			var ok bool
			if ok, err = snap.Storer.has(c.Tree); err == nil && !ok {
				err = fmt.Errorf("%w: tree %s", ErrObjectNotFound, c.Tree)
			}
		}
		if errors.Is(err, ErrObjectNotFound) {
			if n++; n <= maxHistoryProblems {
				add(w.from, "commit %s, which it leads to, or its root tree is missing", w.id)
			}
		} else if err != nil {
			return nil, err
		}
	}
	if n > maxHistoryProblems {
		add(manifest.Key(name), "%d more commits or root trees are missing", n-maxHistoryProblems)
	}
	return problems, nil
}

// splitPackName splits a stored pack's name, "pack-<checksum>-<upload>".
func splitPackName(pack string) (checksum, upload string, ok bool) {
	m := packObject.FindStringSubmatch(pack + ".idx")
	if m == nil || m[2] == "" {
		return "", "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(pack, "pack-"), "-"+m[2]), m[2], true
}

// chunkSizes returns the length of each chunk of an upload that is in the
// store, by its number; -1 for one missing before the last.
func (r *Repos) chunkSizes(ctx context.Context, repo, upload string) ([]int64, error) {
	prefix := manifest.ChunkPrefix(repo, upload)
	var sizes []int64
	err := r.Store.List(ctx, prefix, func(o store.Object) error {
		n, err := strconv.Atoi(strings.TrimPrefix(o.Key, prefix))
		if err != nil || n < 0 || o.Key != manifest.ChunkKey(repo, upload, n) || n > 1<<20 {
			return nil // not a chunk
		}
		for len(sizes) <= n {
			sizes = append(sizes, -1)
		}
		sizes[n] = o.Size
		return nil
	})
	if err != nil {
		return nil, &StoreError{fmt.Errorf("listing %s: %w", prefix, err)}
	}
	return sizes, nil
}

func differs(got, want storedFile) string {
	if got.Size != want.Size {
		return fmt.Sprintf("%d bytes, not %d", got.Size, want.Size)
	}
	return fmt.Sprintf("SHA-256 %s, not %s", got.SHA256, want.SHA256)
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// storedInput is a stored pack as an indexer's input: read forward once
// from its chunks, noting the length and SHA-256 of each, and at offsets.
type storedInput struct {
	ctx          context.Context
	repos        *Repos
	repo, upload string
	sizes        []int64
	size         int64
	back         *chunkReader

	pos   int64
	cur   io.ReadCloser
	sum   hash.Hash
	n     int64
	files []storedFile // of the chunks read to their end
	tail  []byte       // the last bytes read
}

func newStoredInput(ctx context.Context, r *Repos, repo, upload string, sizes []int64) *storedInput {
	in := &storedInput{ctx: ctx, repos: r, repo: repo, upload: upload, sizes: sizes}
	for _, s := range sizes {
		in.size += s
	}
	in.back = newChunkReader(ctx, r, repo, upload, largeBlock, func() []int64 { return sizes })
	return in
}

func (in *storedInput) Close() error {
	if in.cur != nil {
		in.cur.Close()
		in.cur = nil
	}
	return nil
}

func (in *storedInput) Read(p []byte) (int, error) {
	for {
		if in.cur == nil {
			if len(in.files) == len(in.sizes) {
				return 0, io.EOF
			}
			rc, _, err := in.repos.Store.Get(in.ctx, manifest.ChunkKey(in.repo, in.upload, len(in.files)))
			if err != nil {
				return 0, &StoreError{fmt.Errorf("reading chunk %d of %s: %w", len(in.files), in.upload, err)}
			}
			in.cur, in.sum, in.n = rc, sha256.New(), 0
		}
		n, err := in.cur.Read(p)
		if n > 0 {
			in.sum.Write(p[:n])
			in.n += int64(n)
			in.pos += int64(n)
			in.tail = append(in.tail, p[max(0, n-oid.MaxSize):n]...)
			in.tail = in.tail[max(0, len(in.tail)-oid.MaxSize):]
		}
		switch {
		case err == io.EOF:
			in.Close()
			in.files = append(in.files, storedFile{in.n, hex.EncodeToString(in.sum.Sum(nil))})
		case err != nil:
			return n, &StoreError{fmt.Errorf("reading chunk %d of %s: %w", len(in.files), in.upload, err)}
		}
		if n > 0 {
			return n, nil
		}
	}
}

// Seek serves what indexing asks: where it is, and, to learn the pack's
// length and leave the forward reading done, its end.
func (in *storedInput) Seek(offset int64, whence int) (int64, error) {
	switch {
	case whence == io.SeekCurrent && offset == 0:
		return in.pos, nil
	case whence == io.SeekEnd && offset == 0:
		return in.size, in.drain()
	}
	return in.pos, fmt.Errorf("a stored pack is read forward once: seek %d from %d", offset, whence)
}

func (in *storedInput) ReadAt(p []byte, off int64) (int, error) {
	if off >= in.size {
		return 0, io.EOF
	}
	n, err := in.back.ReadAt(p[:min(int64(len(p)), in.size-off)], off)
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}

// drain reads what is left, so that every chunk has been.
func (in *storedInput) drain() error {
	_, err := io.Copy(io.Discard, struct{ io.Reader }{in})
	return err
}

// compareStored compares the object at key with what write writes, and
// describes what write wrote. wrong says how the stored object differs; it
// is empty if it does not.
func (r *Repos) compareStored(ctx context.Context, key string, write func(io.Writer) error) (made storedFile, wrong string, err error) {
	w := &comparing{sum: sha256.New(), same: true}
	rc, _, err := r.Store.Get(ctx, key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		w.same = false
		wrong = "it is missing"
	case err != nil:
		return storedFile{}, "", &StoreError{fmt.Errorf("reading %s: %w", key, err)}
	default:
		defer rc.Close()
		w.stored = bufio.NewReaderSize(rc, 64<<10)
		wrong = "it is not what the pack's bytes give"
	}
	if err := write(w); err != nil {
		return storedFile{}, "", err
	}
	if w.same {
		if _, err := w.stored.ReadByte(); err != io.EOF {
			w.same, w.err = false, err
		}
	}
	if w.err != nil {
		return storedFile{}, "", &StoreError{fmt.Errorf("reading %s: %w", key, w.err)}
	}
	if w.same {
		wrong = ""
	}
	return storedFile{w.n, hex.EncodeToString(w.sum.Sum(nil))}, wrong, nil
}

// comparing compares what is written to it with a stored object.
type comparing struct {
	stored *bufio.Reader
	buf    []byte
	sum    hash.Hash
	n      int64
	same   bool
	err    error // the store's
}

func (w *comparing) Write(p []byte) (int, error) {
	w.sum.Write(p)
	w.n += int64(len(p))
	if w.same {
		if cap(w.buf) < len(p) {
			w.buf = make([]byte, len(p))
		}
		b := w.buf[:len(p)]
		if _, err := io.ReadFull(w.stored, b); err != nil {
			w.same = false
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				w.err = err
			}
		} else if !bytes.Equal(b, p) {
			w.same = false
		}
	}
	return len(p), nil
}
