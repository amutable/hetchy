package repo

import (
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/amutable/hetchy/internal/oid"
)

// storeObject stores an object in a go-git storer, for tests that build
// SHA-1 packs with go-git's encoder.
func storeObject(s storer.EncodedObjectStorer, t plumbing.ObjectType, data []byte) (plumbing.Hash, error) {
	o := s.NewEncodedObject()
	o.SetType(t)
	o.SetSize(int64(len(data)))
	w, err := o.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := w.Write(data); err != nil {
		return plumbing.ZeroHash, err
	}
	if err := w.Close(); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.SetEncodedObject(o)
}

// sha1ID is a go-git SHA-1 hash as an object id.
func sha1ID(h plumbing.Hash) oid.ID { return oid.MustFromBytes(oid.SHA1, h[:]) }

// goGitHash is a SHA-1 object id as a go-git hash.
func goGitHash(id oid.ID) plumbing.Hash {
	var h plumbing.Hash
	copy(h[:], id.Bytes())
	return h
}
