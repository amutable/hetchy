package repo

import (
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/oid"
)

// Upload holds the files of one commit request as they arrive, so a commit
// can be made of files larger than it would be wise to hold: each is kept
// in memory while the upload's share allows, and beyond it written to the
// store, as a push's spilled indexing is (and collected the same way if
// left behind). Close it when the commit is done.
type Upload struct {
	set *spillSet
	// held is the memory the upload may still hold of its files.
	held int
	max  int64
}

// NewUpload returns an upload for a commit to the repository name.
func (r *Repos) NewUpload(ctx context.Context, name string) *Upload {
	return &Upload{set: newSpillSet(ctx, r, name), held: r.spillBytes() / 4, max: r.Sizes().MaxObject}
}

// Close deletes what the upload wrote to the store.
func (u *Upload) Close() { u.set.remove() }

// Body is one uploaded file's content, readable any number of times.
type Body struct {
	size int64
	// sha1 and sha256 are the ids of the blob holding the file in each
	// format: it is hashed before the commit says which repository's.
	sha1, sha256 oid.ID
	sp           *spill
}

// Size is the file's length in bytes.
func (b *Body) Size() int64 { return b.size }

// ID is the id of the blob holding the file, in format f.
func (b *Body) ID(f oid.Format) oid.ID {
	if f == oid.SHA256 {
		return b.sha256
	}
	return b.sha1
}

func (b *Body) open() io.ReadCloser { return b.sp.reader() }

// Add reads one file from r to its end. A file larger than the server's
// object limit is refused with an *ObjectTooLargeError as soon as it
// passes the limit, as it would be in a push.
func (u *Upload) Add(r io.Reader) (*Body, error) {
	sp := u.set.newSpill(u.held, 8<<20)
	buf := make([]byte, 256<<10)
	var size int64
	for {
		n, err := r.Read(buf)
		if n > 0 {
			size += int64(n)
			if size > u.max {
				return nil, &ObjectTooLargeError{Size: size, Limit: u.max}
			}
			if werr := sp.write(buf[:n]); werr != nil {
				return nil, werr
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, &ClientReadError{err}
		}
	}
	if err := sp.seal(); err != nil {
		return nil, err
	}
	if sp.mem != nil {
		u.held = max(0, u.held-len(sp.mem))
	}
	// A blob's id covers its size, known only now: read it back to hash,
	// in both formats at once.
	h1 := oid.NewHasher(oid.SHA1, "blob", size)
	h256 := oid.NewHasher(oid.SHA256, "blob", size)
	rd := sp.reader()
	defer rd.Close()
	if _, err := io.Copy(io.MultiWriter(h1, h256), rd); err != nil {
		return nil, err
	}
	return &Body{size: size, sha1: h1.ID(), sha256: h256.ID(), sp: sp}, nil
}

// packSource is an object to write into a pack: its type, size and a way
// to read its content.
type packSource struct {
	typ  plumbing.ObjectType
	size int64
	open func() (io.ReadCloser, error)
}

// writePackOf writes a pack of object format f holding objs, each whole (no
// deltas), reading each object's content as it goes, so nothing is held
// but one buffer.
func writePackOf(w io.Writer, f oid.Format, objs []packSource) error {
	sum := f.New()
	mw := io.MultiWriter(w, sum)
	var head [12]byte
	copy(head[:], "PACK")
	binary.BigEndian.PutUint32(head[4:], 2)
	binary.BigEndian.PutUint32(head[8:], uint32(len(objs)))
	if _, err := mw.Write(head[:]); err != nil {
		return err
	}
	for _, o := range objs {
		if err := writeEntry(mw, o); err != nil {
			return err
		}
	}
	_, err := w.Write(sum.Sum(nil))
	return err
}

func writeEntry(w io.Writer, o packSource) error {
	if _, err := w.Write(typeSize(o.typ, o.size)); err != nil {
		return err
	}
	rc, err := o.open()
	if err != nil {
		return err
	}
	defer rc.Close()
	z := zlib.NewWriter(w)
	n, err := io.Copy(z, rc)
	if err != nil {
		return err
	}
	if n != o.size {
		return fmt.Errorf("object of %d bytes read as %d", o.size, n)
	}
	return z.Close()
}
