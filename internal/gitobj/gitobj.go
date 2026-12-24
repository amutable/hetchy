// Package gitobj reads and writes Git's commits, trees and tags in either
// object format: the parts of them Hetchy uses, parsed from and encoded to
// the bytes Git hashes. Ids in a tree are raw bytes of the format's length;
// in commits and tags they are hexadecimal of the format's length.
package gitobj

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/filemode"

	"github.com/amutable/hetchy/internal/oid"
)

// Signature is an author, committer or tagger.
type Signature struct {
	Name  string
	Email string
	When  time.Time
}

// encode writes s as Git does: "Name <email> <unix seconds> <+hhmm>".
func (s Signature) encode(b *bytes.Buffer) {
	b.WriteString(s.Name)
	b.WriteString(" <")
	b.WriteString(s.Email)
	b.WriteString("> ")
	b.WriteString(strconv.FormatInt(s.When.Unix(), 10))
	b.WriteByte(' ')
	b.WriteString(s.When.Format("-0700"))
}

// parseSignature reads what follows "author ", "committer " or "tagger ".
// A malformed time reads as the zero time, as Git tolerates it.
func parseSignature(line []byte) Signature {
	var s Signature
	open := bytes.LastIndexByte(line, '<')
	end := bytes.LastIndexByte(line, '>')
	if open < 0 || end < open {
		s.Name = string(bytes.TrimSpace(line))
		return s
	}
	s.Name = string(bytes.TrimSpace(line[:open]))
	s.Email = string(line[open+1 : end])
	fields := strings.Fields(string(line[end+1:]))
	if len(fields) == 0 {
		return s
	}
	secs, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return s
	}
	loc := time.UTC
	if len(fields) > 1 {
		if tz, err := time.Parse("-0700", fields[1]); err == nil {
			_, off := tz.Zone()
			loc = time.FixedZone("", off)
		}
	}
	s.When = time.Unix(secs, 0).In(loc)
	return s
}

// Commit is a commit's tree, parents, author, committer and message.
// Headers it does not model (encoding, gpgsig, mergetag, others) are
// skipped when reading: Hetchy only ever encodes the commits it makes, and
// never rewrites one it read.
type Commit struct {
	// ID is the commit's own id, when its reader knows it; Encode ignores
	// it.
	ID        oid.ID
	Tree      oid.ID
	Parents   []oid.ID
	Author    Signature
	Committer Signature
	Message   string
}

// ParseCommit reads a commit of format f.
func ParseCommit(f oid.Format, data []byte) (*Commit, error) {
	c := &Commit{}
	haveTree := false
	for len(data) > 0 {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			return nil, errors.New("commit: header without a newline")
		}
		line := data[:nl]
		data = data[nl+1:]
		if len(line) == 0 { // the end of the headers
			c.Message = string(data)
			break
		}
		if line[0] == ' ' { // a continuation of a header not modelled
			continue
		}
		key, val, _ := bytes.Cut(line, []byte{' '})
		switch string(key) {
		case "tree":
			if haveTree {
				return nil, errors.New("commit: two trees")
			}
			id, err := oid.Parse(f, string(val))
			if err != nil {
				return nil, fmt.Errorf("commit: tree: %w", err)
			}
			c.Tree, haveTree = id, true
		case "parent":
			id, err := oid.Parse(f, string(val))
			if err != nil {
				return nil, fmt.Errorf("commit: parent: %w", err)
			}
			c.Parents = append(c.Parents, id)
		case "author":
			c.Author = parseSignature(val)
		case "committer":
			c.Committer = parseSignature(val)
		}
	}
	if !haveTree {
		return nil, errors.New("commit: no tree")
	}
	return c, nil
}

// Encode returns the commit as Git writes it.
func (c *Commit) Encode() []byte {
	var b bytes.Buffer
	b.WriteString("tree ")
	b.WriteString(c.Tree.String())
	b.WriteByte('\n')
	for _, p := range c.Parents {
		b.WriteString("parent ")
		b.WriteString(p.String())
		b.WriteByte('\n')
	}
	b.WriteString("author ")
	c.Author.encode(&b)
	b.WriteString("\ncommitter ")
	c.Committer.encode(&b)
	b.WriteString("\n\n")
	b.WriteString(c.Message)
	return b.Bytes()
}

// TreeEntry is one entry of a tree.
type TreeEntry struct {
	Name string
	Mode filemode.FileMode
	ID   oid.ID
}

// Tree is a tree's entries, in Git's order.
type Tree struct {
	Entries []TreeEntry
}

// ParseTree reads a tree of format f: entries of "<mode in octal>
// <name>\x00" and the id's raw bytes.
func ParseTree(f oid.Format, data []byte) (*Tree, error) {
	t := &Tree{}
	n := f.Size()
	for len(data) > 0 {
		sp := bytes.IndexByte(data, ' ')
		if sp < 0 {
			return nil, errors.New("tree: entry without a mode")
		}
		mode, err := filemode.New(string(data[:sp]))
		if err != nil {
			return nil, fmt.Errorf("tree: %w", err)
		}
		data = data[sp+1:]
		nul := bytes.IndexByte(data, 0)
		if nul < 0 {
			return nil, errors.New("tree: entry without a name's end")
		}
		name := string(data[:nul])
		data = data[nul+1:]
		if len(data) < n {
			return nil, fmt.Errorf("tree: entry %q cut short: %d bytes of a %d-byte id", name, len(data), n)
		}
		t.Entries = append(t.Entries, TreeEntry{Name: name, Mode: mode, ID: oid.MustFromBytes(f, data[:n])})
		data = data[n:]
	}
	return t, nil
}

// sortKey is the name a tree entry is ordered by: Git compares a
// directory's name as if it ended in "/".
func (e *TreeEntry) sortKey() string {
	if e.Mode == filemode.Dir {
		return e.Name + "/"
	}
	return e.Name
}

// Sort puts the entries in Git's order.
func (t *Tree) Sort() {
	slices.SortFunc(t.Entries, func(a, b TreeEntry) int { return strings.Compare(a.sortKey(), b.sortKey()) })
}

// Encode returns the tree as Git writes it. The entries must be in Git's
// order (Sort).
func (t *Tree) Encode() []byte {
	var b bytes.Buffer
	for _, e := range t.Entries {
		b.WriteString(strconv.FormatUint(uint64(e.Mode), 8))
		b.WriteByte(' ')
		b.WriteString(e.Name)
		b.WriteByte(0)
		b.Write(e.ID.Raw())
	}
	return b.Bytes()
}

// Entry returns the entry named name, if the tree has one.
func (t *Tree) Entry(name string) (TreeEntry, bool) {
	for _, e := range t.Entries {
		if e.Name == name {
			return e, true
		}
	}
	return TreeEntry{}, false
}

// Tag is an annotated tag's target and the target's type ("commit",
// "tree", "blob" or "tag").
type Tag struct {
	Target     oid.ID
	TargetType string
	Name       string
}

// ParseTag reads an annotated tag of format f.
func ParseTag(f oid.Format, data []byte) (*Tag, error) {
	t := &Tag{}
	for len(data) > 0 {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			nl = len(data)
		}
		line := data[:nl]
		data = data[min(nl+1, len(data)):]
		if len(line) == 0 {
			break
		}
		key, val, _ := bytes.Cut(line, []byte{' '})
		switch string(key) {
		case "object":
			id, err := oid.Parse(f, string(val))
			if err != nil {
				return nil, fmt.Errorf("tag: object: %w", err)
			}
			t.Target = id
		case "type":
			t.TargetType = string(val)
		case "tag":
			t.Name = string(val)
		}
	}
	if t.Target.IsZero() {
		return nil, errors.New("tag: no object")
	}
	return t, nil
}
