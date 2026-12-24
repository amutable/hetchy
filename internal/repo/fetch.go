package repo

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"golang.org/x/sync/errgroup"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/oid"
)

// Filter is a partial-clone object filter.
type Filter struct {
	// Kind is "" (none), "blob:none", "blob:limit", or "tree".
	Kind string
	// BlobLimit is the largest blob sent, for blob:limit.
	BlobLimit int64
	// TreeDepth is the depth below the root tree from which trees and
	// blobs are omitted, for tree:<depth> (0 omits all trees and blobs).
	TreeDepth int
}

// ParseFilter parses a filter spec as Git sends it: blob:none,
// blob:limit=<n>[k|m|g], or tree:<depth>.
func ParseFilter(spec string) (Filter, error) {
	switch {
	case spec == "blob:none":
		return Filter{Kind: "blob:none"}, nil
	case strings.HasPrefix(spec, "blob:limit="):
		v := strings.ToLower(strings.TrimPrefix(spec, "blob:limit="))
		mult := int64(1)
		switch {
		case strings.HasSuffix(v, "k"):
			mult, v = 1<<10, strings.TrimSuffix(v, "k")
		case strings.HasSuffix(v, "m"):
			mult, v = 1<<20, strings.TrimSuffix(v, "m")
		case strings.HasSuffix(v, "g"):
			mult, v = 1<<30, strings.TrimSuffix(v, "g")
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 || n > (1<<62)/mult {
			return Filter{}, invalid("invalid filter %q", spec)
		}
		return Filter{Kind: "blob:limit", BlobLimit: n * mult}, nil
	case strings.HasPrefix(spec, "tree:"):
		n, err := strconv.Atoi(strings.TrimPrefix(spec, "tree:"))
		if err != nil || n < 0 {
			return Filter{}, invalid("invalid filter %q", spec)
		}
		return Filter{Kind: "tree", TreeDepth: n}, nil
	}
	return Filter{}, invalid("unsupported filter %q (supported: blob:none, blob:limit=<n>, tree:<depth>)", spec)
}

// FetchRequest is what a client asks of upload-pack.
type FetchRequest struct {
	Wants, Haves []oid.ID
	// Shallow lists the client's current shallow commits: it has them but
	// not their parents.
	Shallow []oid.ID
	// Depth limits history to that many commits from each want (deepen);
	// with Relative, that many beyond the client's shallow commits.
	Depth    int
	Relative bool
	// Since omits commits older than this (deepen-since).
	Since time.Time
	// Not omits commits reachable from these refs (deepen-not).
	Not        []string
	Filter     Filter
	IncludeTag bool
}

// Deepens reports whether the request changes the shallow boundary.
func (r *FetchRequest) Deepens() bool {
	return r.Depth > 0 || !r.Since.IsZero() || len(r.Not) > 0
}

// FetchPlan is the answer to a FetchRequest: the shallow boundary changes
// to report (when the request deepens) and the objects to send.
type FetchPlan struct {
	Shallow, Unshallow []oid.ID
	Objects            []oid.ID
	// All sends every object of every pack the snapshot lists, without a
	// walk (Objects is empty): a full clone.
	All bool
	// Progress, if set, hears how writing the pack goes before its objects
	// start to flow (a full clone's counting).
	Progress Progress
	// Took is how long planning's stages took, for the log: on object
	// storage each is a series of round trips, and which one a slow fetch
	// spends its time in is what to look at next.
	Took FetchTimings
}

// FetchTimings are the stages of planning a fetch: finding the commits to
// send (and the client's at their edge), walking the trees the client
// has, and walking those to send.
type FetchTimings struct {
	Commits, ClientTrees, NewTrees time.Duration
}

// fullClone reports whether req asks for whole history with nothing to
// leave out: no haves, no shallow boundary, no depth, no filter. Every
// object the listed packs hold is then sent, which is everything reachable
// from any ref, and at worst a few objects that have since become
// unreachable (Git's reachability bitmaps make the same trade).
func (req *FetchRequest) fullClone() bool {
	return len(req.Haves) == 0 && len(req.Shallow) == 0 && !req.Deepens() && req.Filter.Kind == ""
}

// fate is what happens to a commit in a fetch.
type fate int

const (
	unseen     fate = iota
	sent            // in the pack
	had             // the client has it and its history
	shallowHad      // the client has it, without its parents
	cut             // beyond the requested history
)

// PlanFetch decides what to send for req.
func (s *Snapshot) PlanFetch(req *FetchRequest) (*FetchPlan, error) {
	if req.fullClone() {
		for _, w := range req.Wants {
			if !s.Has(w) {
				return nil, fmt.Errorf("not our ref %s", w)
			}
		}
		return &FetchPlan{All: true}, nil
	}
	start := time.Now()
	commits := map[oid.ID]*gitobj.Commit{}
	getCommit := func(h oid.ID) (*gitobj.Commit, error) {
		if c, ok := commits[h]; ok {
			return c, nil
		}
		c, err := s.commit(h)
		if err != nil {
			return nil, err
		}
		commits[h] = c
		return c, nil
	}

	clientShallow := map[oid.ID]bool{}
	for _, h := range req.Shallow {
		clientShallow[h] = true
	}

	// The commits the client has: ancestors of its haves, stopping at its
	// shallow commits (it lacks their parents).
	haveCommits := map[oid.ID]bool{}
	var queue []oid.ID
	for _, c := range s.haveCommits(s.Common(req.Haves)) {
		commits[c.ID] = c
		queue = append(queue, c.ID)
	}
	if len(req.Shallow) == 0 && !req.Deepens() {
		// A full client fetching: only as much of what it has as the walk
		// from the wants can reach before it meets the common history,
		// not the whole history behind its haves.
		var err error
		if haveCommits, err = s.paint(req.Wants, queue, getCommit); err != nil {
			return nil, err
		}
		queue = nil
	}
	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		if haveCommits[h] {
			continue
		}
		haveCommits[h] = true
		if clientShallow[h] {
			continue
		}
		c, err := getCommit(h)
		if err != nil {
			return nil, err
		}
		queue = append(queue, c.Parents...)
	}
	for h := range clientShallow {
		if s.Has(h) {
			haveCommits[h] = true
		}
	}

	// deepen-not: everything reachable from the named refs is cut.
	notSet := map[oid.ID]bool{}
	for _, ref := range req.Not {
		h, err := s.Resolve(ref)
		if err != nil {
			return nil, invalid("deepen-not %s: %v", ref, err)
		}
		queue = []oid.ID{h}
		for len(queue) > 0 {
			h := queue[0]
			queue = queue[1:]
			if notSet[h] {
				continue
			}
			notSet[h] = true
			c, err := getCommit(h)
			if err != nil {
				return nil, err
			}
			queue = append(queue, c.Parents...)
		}
	}

	// Walk from the wants. Depth counts commits from a want (from 1), or
	// with Relative, from beyond the client's shallow commits (0 above them).
	plan := &FetchPlan{}
	extra := []oid.ID{} // explicitly wanted non-commit objects
	fates := map[oid.ID]fate{}
	depth := map[oid.ID]int{}
	type item struct {
		h oid.ID
		d int
	}
	var work []item
	startDepth := 1
	if req.Relative {
		startDepth = 0
	}
	for _, w := range req.Wants {
		typ, _, err := s.Storer.object(w)
		if err != nil {
			return nil, fmt.Errorf("not our ref %s", w)
		}
		h := w
		for typ == plumbing.TagObject {
			extra = append(extra, h)
			t, err := s.tag(h)
			if err != nil {
				return nil, err
			}
			h = t.Target
			if typ, _, err = s.Storer.object(h); err != nil {
				return nil, err
			}
		}
		if typ == plumbing.CommitObject {
			work = append(work, item{h, startDepth})
		} else {
			extra = append(extra, h)
		}
	}
	within := func(c *gitobj.Commit, d int) bool {
		if req.Depth > 0 && d > req.Depth {
			return false
		}
		if !req.Since.IsZero() && c.Committer.When.Before(req.Since) {
			return false
		}
		return !notSet[c.ID]
	}
	for len(work) > 0 {
		it := work[0]
		work = work[1:]
		if prev, ok := depth[it.h]; ok && prev <= it.d {
			continue
		}
		c, err := getCommit(it.h)
		if err != nil {
			return nil, err
		}
		switch {
		case haveCommits[it.h] && !clientShallow[it.h]:
			fates[it.h] = had
			depth[it.h] = it.d
			if !req.Deepens() || !within(c, it.d) {
				continue
			}
			// Deepening: walk on through what the client has, to reach
			// its shallow boundary below.
		case clientShallow[it.h]:
			fates[it.h] = shallowHad
			depth[it.h] = it.d
			if !req.Deepens() {
				continue // not asked to deepen: it stays shallow
			}
		case !within(c, it.d):
			if fates[it.h] != sent {
				fates[it.h] = cut
			}
			continue
		default:
			fates[it.h] = sent
			depth[it.h] = it.d
		}
		next := it.d + 1
		if req.Relative && it.d == 0 && !clientShallow[it.h] {
			next = 0 // still above the client's shallow boundary
		}
		for _, p := range c.Parents {
			work = append(work, item{p, next})
		}
	}

	// The new shallow boundary, and the client's shallow commits it lifts.
	if req.Deepens() {
		for h, f := range fates {
			if f != sent && f != shallowHad {
				continue
			}
			c, _ := getCommit(h)
			anyCut := false
			for _, p := range c.Parents {
				if pf := fates[p]; pf == cut || pf == unseen {
					anyCut = true
				}
			}
			switch {
			case anyCut && f == sent:
				plan.Shallow = append(plan.Shallow, h)
			case !anyCut && f == shallowHad && len(c.Parents) > 0:
				plan.Unshallow = append(plan.Unshallow, h)
			}
		}
		sortHashes(plan.Shallow)
		sortHashes(plan.Unshallow)
	}

	// Objects the client already has: the trees of the commits it has at
	// the edge of what is sent (a cheap stand-in for its whole history;
	// missing some only means sending an object twice).
	skip := map[oid.ID]bool{}
	var hadTrees []oid.ID
	for h, f := range fates {
		if f == had || f == shallowHad {
			c, _ := getCommit(h)
			hadTrees = append(hadTrees, c.Tree)
		}
	}
	plan.Took.Commits = time.Since(start)
	if err := s.markTrees(hadTrees, skip); err != nil {
		return nil, err
	}
	plan.Took.ClientTrees = time.Since(start) - plan.Took.Commits

	var sentCommits []oid.ID
	for h, f := range fates {
		if f == sent {
			sentCommits = append(sentCommits, h)
		}
	}
	sortHashes(sentCommits)
	add := map[oid.ID]bool{}
	var sentTrees []oid.ID
	for _, h := range sentCommits {
		add[h] = true
		c, _ := getCommit(h)
		sentTrees = append(sentTrees, c.Tree)
	}
	if err := s.addTrees(sentTrees, req.Filter, skip, add); err != nil {
		return nil, err
	}
	plan.Took.NewTrees = time.Since(start) - plan.Took.Commits - plan.Took.ClientTrees
	for _, h := range extra {
		typ, _, err := s.Storer.object(h)
		if err != nil {
			return nil, err
		}
		if typ == plumbing.TreeObject {
			if err := s.addTrees([]oid.ID{h}, Filter{}, map[oid.ID]bool{}, add); err != nil {
				return nil, err
			}
		}
		add[h] = true
	}

	// include-tag: annotated tags whose target is being sent.
	if req.IncludeTag {
		for _, ref := range s.RefNames() {
			if !strings.HasPrefix(ref, "refs/tags/") {
				continue
			}
			h, _ := s.Ref(ref)
			var chain []oid.ID
			for s.IsTag(h) {
				chain = append(chain, h)
				t, err := s.tag(h)
				if err != nil {
					break
				}
				h = t.Target
			}
			if len(chain) > 0 && add[h] {
				for _, t := range chain {
					add[t] = true
				}
			}
		}
	}

	for h := range add {
		plan.Objects = append(plan.Objects, h)
	}
	sortHashes(plan.Objects)
	return plan, nil
}

// treeReads is how many objects a fetch's planning reads at once. On object
// storage each read waits tens of milliseconds, and walking trees one at a
// time made a fetch onto ten million objects wait for hundreds of reads in
// a row; the trees of one level of a walk are independent, so
// they are read together.
const treeReads = 32

// eachTree reads the trees hs, treeReads at a time, and calls fn with each
// as it arrives, one call at a time, in no particular order. A tree is
// dropped once fn returns: a level of a fetch's walk can hold tens of
// thousands of trees (every directory each sent commit changed), and
// keeping them all parsed until the level was read took about half a GiB
// for one fetch of 3,000 commits, more than an instance of 1 GiB has to
// spare.
func (s *Snapshot) eachTree(hs []oid.ID, fn func(*gitobj.Tree)) error {
	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(treeReads)
	for _, h := range hs {
		g.Go(func() error {
			t, err := s.tree(h)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			fn(t)
			return nil
		})
	}
	return g.Wait()
}

// markTrees records the trees roots and everything in them, a level of
// the trees at a time.
func (s *Snapshot) markTrees(roots []oid.ID, seen map[oid.ID]bool) error {
	level := roots
	for len(level) > 0 {
		var todo []oid.ID
		for _, h := range level {
			if !seen[h] {
				seen[h] = true
				todo = append(todo, h)
			}
		}
		var next []oid.ID
		err := s.eachTree(todo, func(t *gitobj.Tree) {
			for _, e := range t.Entries {
				switch e.Mode {
				case filemode.Dir:
					next = append(next, e.ID)
				case filemode.Submodule:
				default:
					seen[e.ID] = true
				}
			}
		})
		if err != nil {
			return err
		}
		level = next
	}
	return nil
}

// addTrees adds the trees roots (each at depth 0) and what they hold, as
// the filter allows, except objects in skip: a level of the trees at a
// time, so a tree is judged at the least depth it is found.
func (s *Snapshot) addTrees(roots []oid.ID, f Filter, skip, add map[oid.ID]bool) error {
	level := roots
	for d := 0; len(level) > 0; d++ {
		if f.Kind == "tree" && d >= f.TreeDepth {
			return nil
		}
		var todo []oid.ID
		for _, h := range level {
			if !skip[h] && !add[h] {
				add[h] = true
				todo = append(todo, h)
			}
		}
		var next, blobs []oid.ID
		err := s.eachTree(todo, func(t *gitobj.Tree) {
			for _, e := range t.Entries {
				switch e.Mode {
				case filemode.Dir:
					next = append(next, e.ID)
				case filemode.Submodule:
					// A commit in another repository: never sent.
				default:
					if skip[e.ID] || add[e.ID] {
						continue
					}
					switch f.Kind {
					case "blob:none":
						continue
					case "tree":
						if d+1 >= f.TreeDepth {
							continue
						}
					}
					blobs = append(blobs, e.ID)
				}
			}
		})
		if err != nil {
			return err
		}
		level = next
		if err := s.addBlobs(blobs, f, add); err != nil {
			return err
		}
	}
	return nil
}

// addBlobs adds blobs, except, for a blob:limit filter, those over the
// limit, whose sizes are read treeReads at a time.
func (s *Snapshot) addBlobs(blobs []oid.ID, f Filter, add map[oid.ID]bool) error {
	if f.Kind != "blob:limit" {
		for _, h := range blobs {
			add[h] = true
		}
		return nil
	}
	sizes := make([]int64, len(blobs))
	var g errgroup.Group
	g.SetLimit(treeReads)
	for i, h := range blobs {
		g.Go(func() error {
			var err error
			sizes[i], err = s.Storer.objectSize(h)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i, h := range blobs {
		if sizes[i] <= f.BlobLimit {
			add[h] = true
		}
	}
	return nil
}

func sortHashes(hs []oid.ID) {
	slices.SortFunc(hs, oid.ID.Compare)
}

// Common returns the haves that are in the snapshot, in order. They are
// looked up treeReads at a time: a client sends them by the dozen, and on
// object storage each is a search of a large pack's index, a few round
// trips long.
func (s *Snapshot) Common(haves []oid.ID) []oid.ID {
	has := make([]bool, len(haves))
	var g errgroup.Group
	g.SetLimit(treeReads)
	for i, h := range haves {
		g.Go(func() error {
			// Haves are commits: a commit graph answers without the index.
			if _, ok, err := s.Storer.graphCommit(h); err == nil && ok {
				has[i] = true
				return nil
			}
			has[i] = s.Has(h)
			return nil
		})
	}
	g.Wait()
	var out []oid.ID
	for i, h := range haves {
		if has[i] {
			out = append(out, h)
		}
	}
	return out
}

// haveCommits returns the commits the haves name (peeling tags), read
// treeReads at a time, skipping any that do not name one.
func (s *Snapshot) haveCommits(haves []oid.ID) []*gitobj.Commit {
	out := make([]*gitobj.Commit, len(haves))
	var g errgroup.Group
	g.SetLimit(treeReads)
	for i, h := range haves {
		g.Go(func() error {
			// A commit a graph has needs no peeling (which reads the object
			// to see whether it is a tag).
			if c, ok, err := s.Storer.graphCommit(h); err == nil && ok {
				out[i] = c
				return nil
			}
			if p, err := s.Peel(h); err == nil {
				out[i], _ = s.commit(p)
			}
			return nil
		})
	}
	g.Wait()
	return slices.DeleteFunc(out, func(c *gitobj.Commit) bool { return c == nil })
}

// WritePackFor writes a pack holding every object reachable from wants and
// not from haves.
func (s *Snapshot) WritePackFor(w io.Writer, wants, haves []oid.ID) error {
	plan, err := s.PlanFetch(&FetchRequest{Wants: wants, Haves: haves})
	if err != nil {
		return err
	}
	return s.WritePlan(w, plan)
}
