package repo

import (
	"container/heap"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/oid"
)

// Painting, as Git's upload-pack and merge-base do it: walk back from the
// wants and the haves together, newest commit first, marking each commit
// wanted or had (a commit reached from a had one is had), and stop once
// no commit waiting in the walk is wanted only. The commits found had are
// the edge of what the client has, which is all the walk from the wants
// will meet; the rest of its history is never read. So an incremental
// fetch reads about as many commits as it sends, whatever the history's
// length.
//
// Commit times only order the walk. A skewed clock can let a commit be
// taken for wanted before a path from a have reaches it; then it, and
// what only it reaches, is sent although the client has it: a fetch may
// resend objects, never omit one.

const (
	paintWant = 1 << iota
	paintHave
)

// paintQueue is a max-heap of commits by committer time.
type paintQueue []*gitobj.Commit

func (q paintQueue) Len() int { return len(q) }
func (q paintQueue) Less(i, j int) bool {
	return q[i].Committer.When.After(q[j].Committer.When)
}
func (q paintQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *paintQueue) Push(x any)   { *q = append(*q, x.(*gitobj.Commit)) }
func (q *paintQueue) Pop() any {
	old := *q
	c := old[len(old)-1]
	*q = old[:len(old)-1]
	return c
}

// paint returns the commits the walk from wants would meet that the
// client has, given haveCommits, the commits among its haves.
func (s *Snapshot) paint(wants, haveCommits []oid.ID,
	getCommit func(oid.ID) (*gitobj.Commit, error)) (map[oid.ID]bool, error) {
	flags, err := s.paintFlags(wants, haveCommits, getCommit)
	if err != nil {
		return nil, err
	}
	had := map[oid.ID]bool{}
	for h, f := range flags {
		if f&paintHave != 0 {
			had[h] = true
		}
	}
	return had, nil
}

// removed counts the commits a force push from old to new takes off the
// branch: those reachable from old and not from new, the commits painting
// from old (wanted) and new (had) leaves wanted only. Painting reads only
// as far as their common history; 0 if it cannot be read.
func (s *Snapshot) removed(old, new oid.ID) int {
	commits := map[oid.ID]*gitobj.Commit{}
	get := func(h oid.ID) (*gitobj.Commit, error) {
		if c, ok := commits[h]; ok {
			return c, nil
		}
		c, err := s.commit(h)
		if err == nil {
			commits[h] = c
		}
		return c, err
	}
	flags, err := s.paintFlags([]oid.ID{old}, []oid.ID{new}, get)
	if err != nil {
		return 0
	}
	n := 0
	for _, f := range flags {
		if f == paintWant {
			n++
		}
	}
	return n
}

// paintFlags paints, returning each commit reached and its marks.
func (s *Snapshot) paintFlags(wants, haveCommits []oid.ID,
	getCommit func(oid.ID) (*gitobj.Commit, error)) (map[oid.ID]int, error) {
	flags := map[oid.ID]int{}
	queued := map[oid.ID]bool{}
	wantOnly := 0 // queued commits marked wanted and not had
	var q paintQueue

	// mark adds bits to a commit, queueing it if they are new to it.
	mark := func(h oid.ID, bits int) error {
		old := flags[h]
		now := old | bits
		if now == old {
			return nil
		}
		flags[h] = now
		if queued[h] {
			if old == paintWant && now != paintWant {
				wantOnly--
			}
			return nil
		}
		c, err := getCommit(h)
		if err != nil {
			return err
		}
		queued[h] = true
		if now == paintWant {
			wantOnly++
		}
		heap.Push(&q, c)
		return nil
	}

	for _, h := range haveCommits {
		if err := mark(h, paintHave); err != nil {
			return nil, err
		}
	}
	for _, w := range wants {
		// A commit a graph has needs no peeling, which reads the object.
		if _, ok, err := s.Storer.graphCommit(w); err == nil && ok {
			if err := mark(w, paintWant); err != nil {
				return nil, err
			}
			continue
		}
		h, err := s.Peel(w)
		if err != nil {
			continue
		}
		typ, _, err := s.Storer.object(h)
		if err != nil || typ != plumbing.CommitObject {
			continue // not a commit: the walk from the wants handles it
		}
		if err := mark(h, paintWant); err != nil {
			return nil, err
		}
	}

	for wantOnly > 0 && q.Len() > 0 {
		c := heap.Pop(&q).(*gitobj.Commit)
		queued[c.ID] = false
		f := flags[c.ID]
		if f == paintWant {
			wantOnly--
		}
		// Parents inherit had from a had commit, else wanted.
		bits := paintWant
		if f&paintHave != 0 {
			bits = paintHave
		}
		for _, p := range c.Parents {
			if err := mark(p, bits); err != nil {
				return nil, err
			}
		}
	}
	return flags, nil
}
