package repo

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/store"
)

// GCReport is what garbage collection did to one repository.
type GCReport struct {
	Repo string
	// Deleted lists the packs removed (each with its index, descriptor
	// and chunks).
	Deleted []string
	// Listed counts the packs the manifest lists, which are kept.
	Listed int
	// Young counts unlisted packs kept because they are younger than
	// manifest.GCGrace: a request may still be about to list them.
	Young int
	// Retired counts packs consolidation took off the list within
	// manifest.GCGrace, kept for requests that may still read them.
	Retired int
	// Consolidated counts the packs merged into one before collecting
	// (Consolidate), if the repository had more than ConsolidateAbove.
	Consolidated int
	// Abandoned lists the uploads whose chunks were removed: chunks no
	// descriptor names, left by uploads that failed or were cut off.
	Abandoned []string
	// Uploading counts uploads with chunks no descriptor names that were
	// kept because they are younger than manifest.GCGrace.
	Uploading int
}

var (
	packObject  = regexp.MustCompile(`^(pack-(?:[0-9a-f]{40}|[0-9a-f]{64})(?:-([0-9a-f]{16}))?)\.(idx|entries|graph|chunks)$`)
	chunkObject = regexp.MustCompile(`^([0-9a-f]{16})/[0-9]{6,}$`)
)

// objects is a group of store objects collected together, with the time
// the newest of them was written.
type objects struct {
	keys   []string
	newest time.Time
}

func (g *objects) add(o store.Object) {
	g.keys = append(g.keys, o.Key)
	if o.Modified.After(g.newest) {
		g.newest = o.Modified
	}
}

// group lists the objects under prefix whose remaining key re matches, by
// the match's first group.
func (r *Repos) group(ctx context.Context, prefix string, re *regexp.Regexp) (map[string]*objects, error) {
	groups := map[string]*objects{}
	err := r.Store.List(ctx, prefix, func(o store.Object) error {
		m := re.FindStringSubmatch(strings.TrimPrefix(o.Key, prefix))
		if m == nil {
			return nil // not ours (another repository's, under this prefix)
		}
		g := groups[m[1]]
		if g == nil {
			g = &objects{}
			groups[m[1]] = g
		}
		g.add(o)
		return nil
	})
	return groups, err
}

// GC deletes a repository's packs that its manifest does not list and that
// are older than manifest.GCGrace: the leftovers of pushes and commits that
// lost a race or failed before listing their pack. It also deletes old
// chunks that no pack's descriptor names: uploads that failed or were cut
// off before writing one.
//
// It follows specs/ManifestUpdate.tla: it first finds the old chunks and
// packs (by their store modification times), and only then reads the
// manifest, so a pack listed before that read is seen as listed, and a pack
// old enough to be a candidate can no longer be listed by anyone (requests
// refuse to list a pack after manifest.MaxUpdate). Reading the manifest
// first would race (specs/hazards/GCReadsManifestFirst.cfg). Likewise a
// chunk old enough to be deleted can no longer be named by a descriptor
// (writers refuse to write one after manifest.MaxUpload).
//
// It deletes nothing from a repository with a descriptor in a newer format
// (manifest.NewerFormatError): where such a pack keeps its data is not
// known, so any chunks that look abandoned may be it. A descriptor that is
// only damaged stops nothing: its pack's name says which chunks are its own.
func (r *Repos) GC(ctx context.Context, name string) (*GCReport, error) {
	if !ValidName(name) {
		return nil, ErrInvalidName
	}

	// 0. Consolidate a repository listing many packs first; its old packs
	// are then retired, and kept for the grace period below. An instance
	// too busy for it leaves it to the next collection.
	consolidated := 0
	if m, _, err := manifest.Load(ctx, r.Store, name); err != nil {
		return nil, err
	} else if len(m.Packs) > ConsolidateAbove {
		n, err := r.Consolidate(ctx, name)
		if err != nil && !errors.Is(err, ErrBusy) {
			return nil, err
		}
		consolidated = n
	}

	cutoff := r.now().Add(-manifest.GCGrace)

	// 1. The uploads' chunks, then the packs (a descriptor written in
	// between is seen, so its chunks are not taken for abandoned).
	uploads, err := r.group(ctx, manifest.ChunkPrefix(name, ""), chunkObject)
	if err != nil {
		return nil, err
	}
	packs, err := r.group(ctx, "repos/"+name+"/packs/", packObject)
	if err != nil {
		return nil, err
	}
	described := map[string]bool{} // uploads a descriptor names
	for n, p := range packs {
		if i := strings.LastIndexByte(n, '-'); i > len("pack") &&
			slices.Contains(p.keys, manifest.PackKey(name, n, "chunks")) {
			described[n[i+1:]] = true
		}
	}

	// 2. Then the manifest.
	m, _, err := manifest.Load(ctx, r.Store, name)
	if err != nil {
		return nil, err
	}

	// 3. Pick the old packs it does not list; but not a pack consolidation
	// retired within the grace period, which a request that opened before
	// may still read (specs/PackRetire.tla). And the old uploads no
	// descriptor names.
	rep := &GCReport{Repo: name, Consolidated: consolidated}
	now := r.now()
	var unlisted, abandoned []string
	for _, n := range sortedKeys(packs) {
		p := packs[n]
		switch {
		case slices.Contains(m.Packs, n):
			rep.Listed++
		case !p.newest.Before(cutoff):
			rep.Young++
		case m.RecentlyRetired(n, now):
			rep.Retired++
		default:
			unlisted = append(unlisted, n)
		}
	}
	for _, u := range sortedKeys(uploads) {
		switch {
		case described[u]:
		case !uploads[u].newest.Before(cutoff):
			rep.Uploading++
		default:
			abandoned = append(abandoned, u)
		}
	}
	if len(unlisted) == 0 && len(abandoned) == 0 {
		return rep, nil
	}

	// 4. Read every pack's descriptor before deleting anything.
	for _, n := range sortedKeys(packs) {
		if !slices.Contains(packs[n].keys, manifest.PackKey(name, n, "chunks")) {
			continue // cut off before its descriptor, or while being deleted
		}
		_, err := r.loadDescriptor(ctx, name, n)
		var damaged *DamagedError
		if errors.Is(err, store.ErrNotFound) || errors.As(err, &damaged) {
			continue // another collection has just deleted the pack, or it is damaged
		}
		if err != nil {
			return rep, err
		}
	}

	// 5. Delete the packs, each with its chunks, and the abandoned chunks.
	for _, n := range unlisted {
		if err := r.deletePack(ctx, name, n, packs[n].keys); err != nil {
			return rep, err
		}
		rep.Deleted = append(rep.Deleted, n)
	}
	for _, u := range abandoned {
		for _, k := range uploads[u].keys {
			if err := r.Store.Delete(ctx, k); err != nil {
				return rep, err
			}
		}
		rep.Abandoned = append(rep.Abandoned, u)
	}
	return rep, nil
}

// deletePack deletes a pack's objects: its chunks, those of the upload its
// name ends with, first and its descriptor last, so a collection cut short
// leaves a descriptor the next one finds.
func (r *Repos) deletePack(ctx context.Context, repo, pack string, keys []string) error {
	desc := manifest.PackKey(repo, pack, "chunks")
	if _, upload, ok := splitPackName(pack); ok && slices.Contains(keys, desc) {
		var chunks []string
		err := r.Store.List(ctx, manifest.ChunkPrefix(repo, upload), func(o store.Object) error {
			chunks = append(chunks, o.Key)
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range chunks {
			if err := r.Store.Delete(ctx, k); err != nil {
				return err
			}
		}
	}
	for _, k := range keys {
		if k != desc {
			if err := r.Store.Delete(ctx, k); err != nil {
				return err
			}
		}
	}
	if slices.Contains(keys, desc) {
		return r.Store.Delete(ctx, desc)
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// List returns the names of every repository in the store: each that has a
// manifest, any pack or any chunk (a repository whose first push never
// completed has only those, which GC removes).
func (r *Repos) List(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	err := r.Store.List(ctx, "repos/", func(o store.Object) error {
		rest := strings.TrimPrefix(o.Key, "repos/")
		if n, ok := strings.CutSuffix(rest, "/manifest.json"); ok && ValidName(n) {
			seen[n] = true
		}
		if i := strings.LastIndex(rest, "/packs/"); i > 0 && ValidName(rest[:i]) &&
			packObject.MatchString(rest[i+len("/packs/"):]) {
			seen[rest[:i]] = true
		}
		if i := strings.LastIndex(rest, "/chunks/"); i > 0 && ValidName(rest[:i]) &&
			chunkObject.MatchString(rest[i+len("/chunks/"):]) {
			seen[rest[:i]] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sortedKeys(seen), nil
}
