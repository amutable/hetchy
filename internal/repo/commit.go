package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
)

// Change is one file change of a commit.
type Change struct {
	// Delete removes Path (a file, or a directory and everything in it).
	Delete bool
	Path   string
	// Content and Mode are the new file, for a put. Mode is
	// filemode.Regular, Executable, or Symlink (Content is the target).
	Content []byte
	Mode    filemode.FileMode
	// Body, if set, is the file's content instead of Content: a file of
	// an Upload, read from it as the commit's pack is written.
	Body *Body
}

// Signature is a commit's author or committer.
type Signature struct {
	Name, Email string
	// When is the time of the signature; zero means now.
	When time.Time
}

// CommitRequest describes a commit to apply on top of a branch.
type CommitRequest struct {
	Branch string
	// Expect makes the commit conditional on the branch's head. Nil means
	// unconditional. A pointer to the zero ID means the branch must not
	// exist yet.
	Expect *oid.ID
	// IdempotencyKey, if set, makes a repeat of this request return the
	// commit the first one made instead of committing again.
	IdempotencyKey string
	Message        string
	Author         Signature
	// Committer defaults to Author.
	Committer  *Signature
	Changes    []Change
	AllowEmpty bool
	// ObjectFormat is the object format of the repository, if the commit
	// creates it; zero means the deployment's default. Naming a format
	// other than an existing repository's is refused.
	ObjectFormat oid.Format
}

// CommitResult is what a commit request did.
type CommitResult struct {
	Commit oid.ID
	Tree   oid.ID
	// Parent is zero for a root commit.
	Parent oid.ID
	Branch string
	// Replayed reports that the idempotency key had been used before and
	// this is that earlier request's commit.
	Replayed bool
	// Created reports that the repository did not exist before.
	Created bool
}

// ConflictError is returned when a conditional commit finds the branch is
// not where the caller expected. Current is its head (zero: no branch).
type ConflictError struct{ Current oid.ID }

func (e *ConflictError) Error() string {
	if e.Current.IsZero() {
		return "the branch does not exist, where expectedHead says it is at a commit; nothing was written"
	}
	return "the branch is at " + e.Current.String() + ", not where expectedHead says; nothing was written. " +
		"Read the branch again and make the change on top of it"
}

// InvalidError is returned for a request that cannot be applied as written.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &InvalidError{fmt.Sprintf(format, a...)} }

// ErrNothingToCommit is returned when the changes leave the tree as it was
// and AllowEmpty is not set.
var ErrNothingToCommit = errors.New("nothing to commit: the changes leave the tree unchanged")

// ErrIdempotencyKeyReused is returned when a key already used for another
// branch is sent again.
var ErrIdempotencyKeyReused = errors.New("idempotency key already used for a different branch")

var (
	errRebuild  = errors.New("branch moved: rebuild")
	errReplayed = errors.New("replayed")
)

const maxRebuilds = 8

// Commit applies req as one commit on its branch, creating the repository
// and the branch if needed. It follows specs/ManifestUpdate.tla: the
// idempotency and expected-head checks run inside the manifest update, so a
// duplicate request running concurrently cannot commit twice and a
// conditional commit can only land on the head its caller read.
func (r *Repos) Commit(ctx context.Context, name string, req CommitRequest) (*CommitResult, error) {
	if err := validateCommit(&req); err != nil {
		return nil, err
	}
	ref := "refs/heads/" + req.Branch
	for range maxRebuilds {
		res, err := r.commitOnce(ctx, name, ref, req)
		if errors.Is(err, errRebuild) {
			continue
		}
		return res, err
	}
	return nil, manifest.ErrContention
}

func (r *Repos) commitOnce(ctx context.Context, name, ref string, req CommitRequest) (*CommitResult, error) {
	snap, err := r.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	if req.ObjectFormat.Valid() {
		switch {
		case !snap.Exists():
			snap.Format = req.ObjectFormat
		case req.ObjectFormat != snap.Format:
			return nil, &FormatMismatchError{Repo: snap.Format, Want: req.ObjectFormat}
		}
	}
	if req.Expect != nil && !req.Expect.IsZero() && req.Expect.Format() != snap.Format {
		return nil, invalid("expectedHead %s is a %s id, but this repository's object format is %s", *req.Expect, req.Expect.Format(), snap.Format)
	}
	if res, ok, err := replay(snap.Manifest, snap.Format, req, ref); ok || err != nil {
		return res, err
	}

	current, _ := snap.Ref(ref)
	var base oid.ID
	switch {
	case req.Expect == nil:
		base = current
	case *req.Expect != current:
		// The caller's view is stale; nothing will change that.
		return nil, &ConflictError{Current: current}
	default:
		base = *req.Expect
	}

	commit, tree, objs, err := snap.build(base, req)
	if err != nil {
		return nil, err
	}
	// The pack is written as it is read, so an uploaded file is never held
	// whole.
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writePackOf(pw, snap.Format, objs)) }()
	packName, start, err := snap.WritePack(ctx, pr)
	pr.CloseWithError(errUploadEnded)
	if errors.Is(err, errSamePack) {
		packName, start, err = "", r.now(), nil
	}
	if err != nil {
		return nil, err
	}

	res := &CommitResult{Commit: commit, Tree: tree, Parent: base, Branch: req.Branch, Created: !snap.Exists()}
	var replayed *CommitResult
	_, err = manifest.UpdateSince(ctx, r.Store, name, start, r.now, func(m *manifest.Manifest) error {
		if err := claimFormat(m, snap.Format); err != nil {
			return err
		}
		if prev, ok, err := replay(m, snap.Format, req, ref); ok || err != nil {
			replayed = prev
			if err != nil {
				return err
			}
			return errReplayed
		}
		var cur oid.ID
		if v, ok := m.Refs[ref]; ok {
			id, err := oid.Parse(snap.Format, v)
			if err != nil {
				return fmt.Errorf("ref %s: %w", ref, err)
			}
			cur = id
		}
		if req.Expect != nil && *req.Expect != cur {
			return &ConflictError{Current: cur}
		}
		if cur != base {
			return errRebuild
		}
		m.Refs[ref] = commit.String()
		if packName != "" && !slices.Contains(m.Packs, packName) {
			m.Packs = append([]string{packName}, m.Packs...)
		}
		if m.Head == "" {
			m.Head = ref
		}
		if req.IdempotencyKey != "" {
			if m.Idempotency == nil {
				m.Idempotency = map[string]manifest.Record{}
			}
			m.Idempotency[req.IdempotencyKey] = manifest.Record{Ref: ref, Commit: commit.String(), At: r.now()}
		}
		return nil
	})
	if errors.Is(err, errReplayed) {
		return replayed, nil
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// replay answers a request whose idempotency key is already recorded, in a
// repository of format f.
func replay(m *manifest.Manifest, f oid.Format, req CommitRequest, ref string) (*CommitResult, bool, error) {
	if req.IdempotencyKey == "" {
		return nil, false, nil
	}
	rec, ok := m.Idempotency[req.IdempotencyKey]
	if !ok {
		return nil, false, nil
	}
	if rec.Ref != ref {
		return nil, true, ErrIdempotencyKeyReused
	}
	commit, err := oid.Parse(f, rec.Commit)
	if err != nil {
		return nil, true, fmt.Errorf("idempotency record %q: %w", req.IdempotencyKey, err)
	}
	return &CommitResult{Commit: commit, Branch: req.Branch, Replayed: true}, true, nil
}

func validateCommit(req *CommitRequest) error {
	if !validRefName("refs/heads/" + req.Branch) {
		return invalid("invalid branch name %q", req.Branch)
	}
	if strings.TrimSpace(req.Message) == "" {
		return invalid("a commit message is required")
	}
	if err := validSignature(req.Author, "author"); err != nil {
		return err
	}
	if req.Committer != nil {
		if err := validSignature(*req.Committer, "committer"); err != nil {
			return err
		}
	}
	if len(req.Changes) == 0 && !req.AllowEmpty {
		return ErrNothingToCommit
	}
	if len(req.IdempotencyKey) > 200 {
		return invalid("idempotency key longer than 200 bytes")
	}
	seen := map[string]bool{}
	for i := range req.Changes {
		c := &req.Changes[i]
		p, err := CleanPath(c.Path)
		if err != nil {
			return err
		}
		if p == "" {
			return invalid("a change needs a path")
		}
		if seen[p] {
			return invalid("path %q changed twice", p)
		}
		seen[p] = true
		c.Path = p
		if !c.Delete {
			switch c.Mode {
			case 0:
				c.Mode = filemode.Regular
			case filemode.Regular, filemode.Executable, filemode.Symlink:
			default:
				return invalid("path %q: mode must be 100644, 100755, or 120000", p)
			}
		}
	}
	return nil
}

func validSignature(s Signature, what string) error {
	if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Email) == "" {
		return invalid("%s name and email are required", what)
	}
	if strings.ContainsAny(s.Name+s.Email, "<>\n\x00") {
		return invalid("%s name and email may not contain <, >, newlines or NUL", what)
	}
	return nil
}

// CleanPath checks a path inside a repository and returns it in canonical
// form (no leading or trailing slash). The empty path is the root.
func CleanPath(p string) (string, error) {
	p = strings.Trim(p, "/")
	if p == "" {
		return "", nil
	}
	if len(p) > 4096 || strings.ContainsAny(p, "\x00\\") {
		return "", invalid("invalid path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return "", invalid("invalid path %q", p)
		}
	}
	return p, nil
}

// dir is a tree being edited: entries keep their object ids unless a child
// directory is opened for editing.
type dir struct {
	entries map[string]gitobj.TreeEntry
	subdirs map[string]*dir
}

func (s *Snapshot) loadDir(h oid.ID) (*dir, error) {
	d := &dir{entries: map[string]gitobj.TreeEntry{}, subdirs: map[string]*dir{}}
	if h.IsZero() {
		return d, nil
	}
	t, err := s.tree(h)
	if err != nil {
		return nil, err
	}
	for _, e := range t.Entries {
		d.entries[e.Name] = e
	}
	return d, nil
}

// open returns the subdirectory name of d for editing, creating it if
// create is set.
func (s *Snapshot) open(d *dir, name, full string, create bool) (*dir, error) {
	if sub, ok := d.subdirs[name]; ok {
		return sub, nil
	}
	e, ok := d.entries[name]
	switch {
	case ok && e.Mode != filemode.Dir:
		return nil, invalid("path %q: %q is a file, not a directory", full, name)
	case !ok && !create:
		return nil, nil
	}
	sub, err := s.loadDir(e.ID) // the zero ID if there is no such entry
	if err != nil {
		return nil, err
	}
	d.subdirs[name] = sub
	return sub, nil
}

// build makes the commit's trees and the commit, and returns the objects
// its pack must hold: those, and every file put (uploaded files read from
// their Upload when the pack is written).
func (s *Snapshot) build(base oid.ID, req CommitRequest) (commit, tree oid.ID, objs []packSource, err error) {
	var baseTree oid.ID
	if !base.IsZero() {
		c, err := s.commit(base)
		if err != nil {
			return commit, tree, nil, fmt.Errorf("base commit %s: %w", base, err)
		}
		baseTree = c.Tree
	}
	root, err := s.loadDir(baseTree)
	if err != nil {
		return commit, tree, nil, err
	}
	mem := newObjectSet(s.Format)
	bodies := map[oid.ID]*Body{}
	for _, c := range req.Changes {
		segs := strings.Split(c.Path, "/")
		d := root
		for i, seg := range segs[:len(segs)-1] {
			d, err = s.open(d, seg, strings.Join(segs[:i+1], "/"), !c.Delete)
			if err != nil {
				return commit, tree, nil, err
			}
			if d == nil {
				return commit, tree, nil, invalid("path %q does not exist", c.Path)
			}
		}
		leaf := segs[len(segs)-1]
		if c.Delete {
			if _, ok := d.entries[leaf]; !ok {
				return commit, tree, nil, invalid("path %q does not exist", c.Path)
			}
			delete(d.entries, leaf)
			delete(d.subdirs, leaf)
			continue
		}
		if e, ok := d.entries[leaf]; ok && e.Mode == filemode.Dir {
			return commit, tree, nil, invalid("path %q is a directory", c.Path)
		}
		var h oid.ID
		if c.Body != nil {
			h = c.Body.ID(s.Format)
			bodies[h] = c.Body
		} else {
			h = mem.add(plumbing.BlobObject, c.Content)
		}
		d.entries[leaf] = gitobj.TreeEntry{Name: leaf, Mode: c.Mode, ID: h}
	}
	tree = writeDir(mem, root)
	if tree == baseTree && !req.AllowEmpty {
		return commit, tree, nil, ErrNothingToCommit
	}
	if tree.IsZero() {
		// Every file was deleted: commit the empty tree.
		tree = mem.add(plumbing.TreeObject, (&gitobj.Tree{}).Encode())
	}

	now := s.repos.now()
	author := sig(req.Author, now)
	committer := author
	if req.Committer != nil {
		committer = sig(*req.Committer, now)
	}
	c := &gitobj.Commit{Author: author, Committer: committer, Message: req.Message, Tree: tree}
	if !base.IsZero() {
		c.Parents = []oid.ID{base}
	}
	commit = mem.add(plumbing.CommitObject, c.Encode())

	// Each object once: a pack may not hold one twice.
	for _, id := range mem.order {
		o := mem.objs[id]
		delete(bodies, id)
		objs = append(objs, packSource{o.typ, int64(len(o.data)), func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(o.data)), nil
		}})
	}
	for _, b := range bodies {
		objs = append(objs, packSource{plumbing.BlobObject, b.size, func() (io.ReadCloser, error) { return b.open(), nil }})
	}
	return commit, tree, objs, nil
}

func sig(s Signature, now time.Time) gitobj.Signature {
	when := s.When
	if when.IsZero() {
		when = now
	}
	return gitobj.Signature{Name: s.Name, Email: s.Email, When: when}
}

// objectSet holds the objects a commit makes, each once, in the order
// they were made.
type objectSet struct {
	f     oid.Format
	objs  map[oid.ID]decodedObject
	order []oid.ID
}

func newObjectSet(f oid.Format) *objectSet {
	return &objectSet{f: f, objs: map[oid.ID]decodedObject{}}
}

// add keeps an object of type typ and returns its id.
func (m *objectSet) add(typ plumbing.ObjectType, data []byte) oid.ID {
	id := oid.Compute(m.f, typ.String(), data)
	if _, ok := m.objs[id]; !ok {
		m.objs[id] = decodedObject{typ, data}
		m.order = append(m.order, id)
	}
	return id
}

// writeDir stores the edited directories under d, bottom up, and returns
// d's tree id; zero if d is empty (Git has no empty directories).
func writeDir(mem *objectSet, d *dir) oid.ID {
	for name, sub := range d.subdirs {
		h := writeDir(mem, sub)
		if h.IsZero() {
			delete(d.entries, name)
			continue
		}
		d.entries[name] = gitobj.TreeEntry{Name: name, Mode: filemode.Dir, ID: h}
	}
	if len(d.entries) == 0 {
		return oid.ID{}
	}
	t := &gitobj.Tree{Entries: make([]gitobj.TreeEntry, 0, len(d.entries))}
	for _, e := range d.entries {
		t.Entries = append(t.Entries, e)
	}
	t.Sort()
	return mem.add(plumbing.TreeObject, t.Encode())
}
