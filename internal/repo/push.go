package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
)

// Command is one ref update of a push: set Ref from Old to New. A zero Old
// creates the ref; a zero New deletes it.
type Command struct {
	Old, New oid.ID
	Ref      string
}

// Result is what became of one Command: Err is empty if it was applied, else
// the reason it was not, in Git's report-status words.
type Result struct {
	Ref string
	Err string
	// NonFastForward reports a branch update that does not descend from the
	// branch's current commit (a force push). It is set whether the update
	// was refused or applied.
	NonFastForward bool
	// AwaitsConfirm reports a force push refused until it is pushed again
	// within manifest.ConfirmWindow (ConfirmNonFastForward).
	AwaitsConfirm bool
	// Removed counts, for a force push, the commits it takes off the
	// branch (reachable from Old, not from New).
	Removed int
	// Old and New are the command's values, for messages.
	Old, New oid.ID
}

// NonFastForwardPolicy says what becomes of a push that moves a branch to a
// commit not descended from its current one.
type NonFastForwardPolicy int

const (
	// AcceptNonFastForward applies it, with a warning.
	AcceptNonFastForward NonFastForwardPolicy = iota
	// ConfirmNonFastForward refuses it the first time, saying what it would
	// do, and applies it when the same pusher pushes it again within
	// manifest.ConfirmWindow (specs/ForcePushConfirm.tla).
	ConfirmNonFastForward
	// RefuseNonFastForward refuses it.
	RefuseNonFastForward
)

// PushOptions controls Push.
type PushOptions struct {
	// Atomic applies all commands or none.
	Atomic bool
	// NonFastForward is what becomes of a force push.
	NonFastForward NonFastForwardPolicy
	// Pusher identifies who pushes (an account's email), so a confirmation
	// is theirs alone; empty for an anonymous server.
	Pusher string
	// ObjectFormat is the format of the pusher's repository, which a push
	// creating the repository creates it in; zero for none named (the
	// deployment's default applies).
	ObjectFormat oid.Format
}

// PackError is returned when the pushed pack cannot be read; Git reports it
// as the "unpack" status.
type PackError struct{ Err error }

func (e *PackError) Error() string { return e.Err.Error() }
func (e *PackError) Unwrap() error { return e.Err }

var (
	errNothingToDo = errors.New("no command can be applied")
	errAtomic      = errors.New("atomic push failed")
)

// Push applies the commands, with the objects of pack (nil if the push only
// deletes), as one manifest update. A command is applied only if its ref
// still has the Old value when the manifest is written — checked inside the
// compare-and-swap, as specs/ManifestUpdate.tla requires — so concurrent
// pushes to the same ref resolve as they would in one local repository. A
// push to a repository that does not exist creates it.
func (r *Repos) Push(ctx context.Context, name string, cmds []Command, pack io.Reader, opt PushOptions) ([]Result, error) {
	snap, err := r.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	switch f := opt.ObjectFormat; {
	case f == 0:
	case !f.Valid():
		return nil, &PackError{fmt.Errorf("the pushed repository's object format is not one this server knows (it knows sha256 and sha1)")}
	case !snap.Exists():
		snap.Format = f // created in the pusher's format
	case f != snap.Format:
		return nil, &PackError{&FormatMismatchError{Repo: snap.Format, Want: f}}
	}

	packName := ""
	start := r.now()
	if pack != nil {
		packName, start, err = snap.WritePack(ctx, pack)
		if errors.Is(err, errSamePack) {
			packName, start, err = "", r.now(), nil
		}
		if err != nil {
			return nil, &PackError{err}
		}
	}

	// Checks that depend only on objects, made once against the snapshot.
	pre := make([]string, len(cmds))
	nonFF := make([]bool, len(cmds))
	removed := make([]int, len(cmds))
	for i, c := range cmds {
		pre[i], nonFF[i] = snap.check(c, opt)
		if nonFF[i] {
			removed[i] = snap.removed(c.Old, c.New)
		}
	}

	results := make([]Result, len(cmds))
	_, err = manifest.UpdateSince(ctx, r.Store, name, start, r.now, func(m *manifest.Manifest) error {
		// A push creating the repository records its format; one racing
		// another's creation in the other format is refused.
		if err := claimFormat(m, snap.Format); err != nil {
			return err
		}
		applied, awaiting := 0, 0
		now := r.now()
		for i, c := range cmds {
			results[i] = Result{Ref: c.Ref, Err: pre[i], NonFastForward: nonFF[i], Removed: removed[i], Old: c.Old, New: c.New}
			if pre[i] != "" {
				continue
			}
			cur, exists := m.Refs[c.Ref]
			switch {
			case c.Old.IsZero() && exists:
				results[i].Err = "already exists"
			case !c.Old.IsZero() && (!exists || cur != c.Old.String()):
				// Stale: the branch moved since the client read it, and
				// no confirmation can apply (specs/ForcePushConfirm.tla).
				results[i].Err = "fetch first"
			case nonFF[i] && opt.NonFastForward == ConfirmNonFastForward:
				// Decided here, inside the compare-and-swap, so the
				// confirmation used is the one in the manifest written.
				key := manifest.ConfirmKey(opt.Pusher, c.Ref, c.Old.String(), c.New.String())
				if !m.Confirm(key, now) {
					m.AwaitConfirm(key, now)
					results[i].Err = "force push: push it again within a minute to confirm"
					results[i].AwaitsConfirm = true
					awaiting++
				}
			}
		}
		failed := slices.ContainsFunc(results, func(r Result) bool { return r.Err != "" })
		if opt.Atomic && failed {
			for i := range results {
				if results[i].Err == "" {
					results[i].Err = "atomic push failed"
				}
			}
			if awaiting > 0 {
				return nil // nothing applied, but the refusals are recorded
			}
			return errAtomic
		}
		for i, c := range cmds {
			if results[i].Err != "" {
				continue
			}
			applied++
			if c.New.IsZero() {
				delete(m.Refs, c.Ref)
			} else {
				m.Refs[c.Ref] = c.New.String()
			}
		}
		if applied == 0 {
			if awaiting > 0 {
				return nil // the refusals are recorded, to be confirmed
			}
			return errNothingToDo
		}
		if packName != "" && !slices.Contains(m.Packs, packName) {
			m.Packs = append([]string{packName}, m.Packs...)
		}
		if m.Head == "" {
			m.Head = defaultHead(m.Refs)
		}
		return nil
	})
	if errors.Is(err, errNothingToDo) || errors.Is(err, errAtomic) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return results, nil
}

// check validates a command against the objects alone, and reports whether
// it moves a branch to a commit that does not descend from its old one.
func (s *Snapshot) check(c Command, opt PushOptions) (errText string, nonFF bool) {
	if !validRefName(c.Ref) {
		return "invalid ref name", false
	}
	for _, id := range []oid.ID{c.Old, c.New} {
		if !id.IsZero() && id.Format() != s.Format {
			return fmt.Sprintf("object id %s is not %s, this repository's object format", id, s.Format), false
		}
	}
	if c.New.IsZero() {
		return "", false
	}
	typ, _, err := s.Storer.object(c.New)
	if err != nil {
		return "missing necessary objects", false
	}
	if strings.HasPrefix(c.Ref, "refs/heads/") {
		if typ != plumbing.CommitObject {
			return "branch must point to a commit", false
		}
		// Only an old value the snapshot has can be judged; one it lacks
		// fails the old-value check anyway ("fetch first").
		if !c.Old.IsZero() && s.Has(c.Old) && !s.descends(c.New, c.Old) {
			if opt.NonFastForward == RefuseNonFastForward {
				return "non-fast-forward", true
			}
			return "", true
		}
	}
	return "", false
}

// descends reports whether commit h has anc as an ancestor (or is it).
func (s *Snapshot) descends(h, anc oid.ID) bool {
	seen := map[oid.ID]bool{h: true}
	queue := []oid.ID{h}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == anc {
			return true
		}
		c, err := s.commit(id)
		if err != nil {
			return false
		}
		for _, p := range c.Parents {
			if !seen[p] {
				seen[p] = true
				queue = append(queue, p)
			}
		}
	}
	return false
}

func validRefName(name string) bool {
	if !strings.HasPrefix(name, "refs/") || len(name) > 1024 {
		return false
	}
	for _, part := range strings.Split(name[len("refs/"):], "/") {
		if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	for _, bad := range []string{"..", "@{", "\\", " ", "~", "^", ":", "?", "*", "[", "\x7f"} {
		if strings.Contains(name, bad) {
			return false
		}
	}
	for _, r := range name {
		if r < 0x20 {
			return false
		}
	}
	return !strings.HasSuffix(name, "/") && !strings.HasSuffix(name, ".")
}

// defaultHead picks what HEAD names in a new repository: main, then master,
// then the first branch.
func defaultHead(refs map[string]string) string {
	for _, b := range []string{"refs/heads/main", "refs/heads/master"} {
		if _, ok := refs[b]; ok {
			return b
		}
	}
	var branches []string
	for r := range refs {
		if strings.HasPrefix(r, "refs/heads/") {
			branches = append(branches, r)
		}
	}
	if len(branches) == 0 {
		return ""
	}
	slices.Sort(branches)
	return branches[0]
}
