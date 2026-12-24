package repo

import (
	"errors"
	"fmt"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/oid"
)

// Objects are read from a snapshot's packs by id and parsed with gitobj,
// in the repository's object format.

// ErrObjectNotFound is returned for an object the snapshot does not hold,
// or holds as another type than asked.
var ErrObjectNotFound = plumbing.ErrObjectNotFound

// object returns the type and content of the object id. The content may
// be shared with the decoded-object cache: callers must not change it.
func (s *Snapshot) object(id oid.ID) (plumbing.ObjectType, []byte, error) {
	return s.Storer.object(id)
}

// objectOf returns the content of id, which must be of type want.
func (s *Snapshot) objectOf(want plumbing.ObjectType, id oid.ID) ([]byte, error) {
	typ, data, err := s.Storer.object(id)
	if err != nil {
		return nil, err
	}
	if typ != want {
		return nil, fmt.Errorf("%w: %s is a %s, not a %s", ErrObjectNotFound, id, typ, want)
	}
	return data, nil
}

// commit returns the commit id: from a pack's commit graph if one has it
// (its tree, parents and committer time, which is all walks need), else
// parsed from the object, with its author and message too.
func (s *Snapshot) commit(id oid.ID) (*gitobj.Commit, error) {
	if c, ok, err := s.Storer.graphCommit(id); err != nil || ok {
		return c, err
	}
	data, err := s.objectOf(plumbing.CommitObject, id)
	if err != nil {
		return nil, err
	}
	c, err := gitobj.ParseCommit(s.Format, data)
	if err != nil {
		return nil, fmt.Errorf("commit %s: %w", id, err)
	}
	c.ID = id
	return c, nil
}

// tree returns the tree id, parsed.
func (s *Snapshot) tree(id oid.ID) (*gitobj.Tree, error) {
	data, err := s.objectOf(plumbing.TreeObject, id)
	if err != nil {
		return nil, err
	}
	t, err := gitobj.ParseTree(s.Format, data)
	if err != nil {
		return nil, fmt.Errorf("tree %s: %w", id, err)
	}
	return t, nil
}

// tag returns the annotated tag id, parsed.
func (s *Snapshot) tag(id oid.ID) (*gitobj.Tag, error) {
	data, err := s.objectOf(plumbing.TagObject, id)
	if err != nil {
		return nil, err
	}
	t, err := gitobj.ParseTag(s.Format, data)
	if err != nil {
		return nil, fmt.Errorf("tag %s: %w", id, err)
	}
	return t, nil
}

// Commit returns the commit id's tree, parents and committer time (and,
// when it is read from the object rather than a commit graph, its author
// and message).
func (s *Snapshot) Commit(id oid.ID) (*gitobj.Commit, error) { return s.commit(id) }

// treeEntry returns the entry at path (slash-separated, not empty) in the
// tree root.
func (s *Snapshot) treeEntry(root oid.ID, path string) (gitobj.TreeEntry, error) {
	t, err := s.tree(root)
	if err != nil {
		return gitobj.TreeEntry{}, err
	}
	for {
		name, rest, more := cutPath(path)
		e, ok := t.Entry(name)
		if !ok {
			return gitobj.TreeEntry{}, errEntryNotFound
		}
		if !more {
			return e, nil
		}
		if e.Mode != filemode.Dir {
			return gitobj.TreeEntry{}, errEntryNotFound
		}
		if t, err = s.tree(e.ID); err != nil {
			return gitobj.TreeEntry{}, err
		}
		path = rest
	}
}

var errEntryNotFound = errors.New("no such entry")

func cutPath(p string) (first, rest string, more bool) {
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			return p[:i], p[i+1:], true
		}
	}
	return p, "", false
}
