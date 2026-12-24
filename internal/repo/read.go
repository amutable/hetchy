package repo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/oid"
)

// ErrRevNotFound is returned when a commit-ish or path names nothing.
var ErrRevNotFound = errors.New("not found")

// Resolve turns a commit-ish into a commit id: HEAD, a ref name (as Git
// looks it up: exact, refs/<x>, refs/tags/<x>, refs/heads/<x>), or a full
// or unambiguous abbreviated object id (at least 4 hex digits), followed by
// any number of ~<n> and ^<n> suffixes. Tags are peeled to their commit.
func (s *Snapshot) Resolve(rev string) (oid.ID, error) {
	if rev == "" || len(rev) > 1024 {
		return oid.ID{}, invalid("invalid revision %q", rev)
	}
	i := strings.IndexAny(rev, "~^")
	if i < 0 {
		i = len(rev)
	}
	h, err := s.resolveBase(rev[:i])
	if err != nil {
		return h, err
	}
	if h, err = s.peelToCommit(h); err != nil {
		return h, err
	}
	rest := rev[i:]
	for rest != "" {
		op := rest[0]
		rest = rest[1:]
		j := 0
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			j++
		}
		n := 1
		if j > 0 {
			if n, err = strconv.Atoi(rest[:j]); err != nil || n > 100000 {
				return oid.ID{}, invalid("invalid revision %q", rev)
			}
		}
		rest = rest[j:]
		c, err := s.commit(h)
		if err != nil {
			return oid.ID{}, err
		}
		switch op {
		case '~':
			for range n {
				if len(c.Parents) == 0 {
					return oid.ID{}, fmt.Errorf("%w: %s goes past the first commit", ErrRevNotFound, rev)
				}
				h = c.Parents[0]
				if c, err = s.commit(h); err != nil {
					return oid.ID{}, err
				}
			}
		case '^':
			if n == 0 {
				continue
			}
			if n > len(c.Parents) {
				return oid.ID{}, fmt.Errorf("%w: %s has no parent %d", ErrRevNotFound, h, n)
			}
			h = c.Parents[n-1]
		}
	}
	return h, nil
}

func (s *Snapshot) resolveBase(name string) (oid.ID, error) {
	if name == "HEAD" {
		if _, h, ok := s.Head(); ok {
			return h, nil
		}
		return oid.ID{}, fmt.Errorf("%w: HEAD", ErrRevNotFound)
	}
	for _, ref := range []string{name, "refs/" + name, "refs/tags/" + name, "refs/heads/" + name} {
		if strings.HasPrefix(ref, "refs/") {
			if h, ok := s.Ref(ref); ok {
				return h, nil
			}
		}
	}
	if len(name) >= 4 && len(name) <= s.Format.HexSize() && isHex(name) {
		name = strings.ToLower(name)
		if len(name) == s.Format.HexSize() {
			if h, err := oid.Parse(s.Format, name); err == nil && s.Has(h) {
				return h, nil
			}
		} else if h, err := s.abbrev(name); err == nil || !errors.Is(err, ErrRevNotFound) {
			return h, err
		}
	}
	return oid.ID{}, fmt.Errorf("%w: %s", ErrRevNotFound, name)
}

// abbrev finds the one object whose id starts with prefix.
func (s *Snapshot) abbrev(prefix string) (oid.ID, error) {
	matches := map[oid.ID]bool{}
	err := s.Storer.forEachID(func(h oid.ID) {
		if strings.HasPrefix(h.String(), prefix) {
			matches[h] = true
		}
	})
	if err != nil {
		return oid.ID{}, err
	}
	switch len(matches) {
	case 0:
		return oid.ID{}, fmt.Errorf("%w: %s", ErrRevNotFound, prefix)
	case 1:
		for h := range matches {
			return h, nil
		}
	}
	return oid.ID{}, invalid("object id %s is ambiguous", prefix)
}

func isHex(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func (s *Snapshot) peelToCommit(h oid.ID) (oid.ID, error) {
	h, err := s.Peel(h)
	if err != nil {
		return h, err
	}
	typ, _, err := s.Storer.object(h)
	if err != nil {
		return h, fmt.Errorf("%w: %s", ErrRevNotFound, h)
	}
	if typ != plumbing.CommitObject {
		return h, invalid("%s is a %s, not a commit", h, typ)
	}
	return h, nil
}

// Entry is one entry of a tree listing.
type Entry struct {
	Path string // from the repository root
	Name string
	Mode filemode.FileMode
	Type string // "blob", "tree", or "commit" (a submodule)
	ID   oid.ID
	Size int64 // blobs only
}

// MaxEntries bounds a recursive listing.
const MaxEntries = 10000

// ErrNotADirectory and ErrNotAFile are returned for a path of the wrong
// kind.
var (
	ErrNotADirectory = errors.New("not a directory")
	ErrNotAFile      = errors.New("not a file")
)

// CommitTree returns a commit's root tree id.
func (s *Snapshot) CommitTree(commit oid.ID) (oid.ID, error) {
	c, err := s.commit(commit)
	if err != nil {
		return oid.ID{}, err
	}
	return c.Tree, nil
}

// List lists the directory at path in commit; recursive lists everything
// beneath it. truncated reports that MaxEntries was reached.
func (s *Snapshot) List(commit oid.ID, path string, recursive bool) (entries []Entry, truncated bool, err error) {
	path, err = CleanPath(path)
	if err != nil {
		return nil, false, err
	}
	c, err := s.commit(commit)
	if err != nil {
		return nil, false, err
	}
	t, err := s.tree(c.Tree)
	if err != nil {
		return nil, false, err
	}
	if path != "" {
		e, err := s.treeEntry(c.Tree, path)
		if errors.Is(err, errEntryNotFound) {
			return nil, false, fmt.Errorf("%w: %s", ErrRevNotFound, path)
		}
		if err != nil {
			return nil, false, err
		}
		if e.Mode != filemode.Dir {
			return nil, false, fmt.Errorf("%w: %s", ErrNotADirectory, path)
		}
		if t, err = s.tree(e.ID); err != nil {
			return nil, false, err
		}
	}
	var walk func(t *gitobj.Tree, prefix string) error
	walk = func(t *gitobj.Tree, prefix string) error {
		for _, te := range t.Entries {
			if len(entries) >= MaxEntries {
				truncated = true
				return nil
			}
			e := Entry{Path: joinPath(prefix, te.Name), Name: te.Name, Mode: te.Mode, ID: te.ID}
			switch te.Mode {
			case filemode.Dir:
				e.Type = "tree"
			case filemode.Submodule:
				e.Type = "commit"
			default:
				e.Type = "blob"
				if e.Size, err = s.Storer.objectSize(te.ID); err != nil {
					return err
				}
			}
			entries = append(entries, e)
			if recursive && te.Mode == filemode.Dir {
				sub, err := s.tree(te.ID)
				if err != nil {
					return err
				}
				if err := walk(sub, e.Path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return entries, truncated, walk(t, path)
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// Blob opens the file at path in commit.
func (s *Snapshot) Blob(commit oid.ID, path string) (Entry, io.ReadCloser, error) {
	path, err := CleanPath(path)
	if err != nil {
		return Entry{}, nil, err
	}
	if path == "" {
		return Entry{}, nil, fmt.Errorf("%w: the root is a directory", ErrNotAFile)
	}
	c, err := s.commit(commit)
	if err != nil {
		return Entry{}, nil, err
	}
	te, err := s.treeEntry(c.Tree, path)
	if errors.Is(err, errEntryNotFound) {
		return Entry{}, nil, fmt.Errorf("%w: %s", ErrRevNotFound, path)
	}
	if err != nil {
		return Entry{}, nil, err
	}
	if !te.Mode.IsFile() {
		return Entry{}, nil, fmt.Errorf("%w: %s", ErrNotAFile, path)
	}
	data, err := s.objectOf(plumbing.BlobObject, te.ID)
	if err != nil {
		return Entry{}, nil, err
	}
	return Entry{Path: path, Name: te.Name, Mode: te.Mode, Type: "blob", ID: te.ID, Size: int64(len(data))},
		io.NopCloser(bytes.NewReader(data)), nil
}
