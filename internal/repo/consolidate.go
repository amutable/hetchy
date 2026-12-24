package repo

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/amutable/hetchy/internal/manifest"
)

// ConsolidateAbove is how many packs a repository may list before garbage
// collection consolidates them.
const ConsolidateAbove = 8

// KeepLargeRatio is how many times larger than all the other listed packs
// together the largest must be for consolidation to leave it as it is and
// merge only the others. Once the others grow past a KeepLargeRatio-th of
// it, all are merged again: so the large pack is rewritten only after
// about that share of its size has been pushed on top of it, and a
// repository settles into one large pack and one small one.
const KeepLargeRatio = 4

var (
	errConsolidationEnded = errors.New("consolidation ended")
	errPacksChanged       = errors.New("the packs consolidated are no longer all listed")
)

// Consolidate merges the repository's listed packs into one, and returns
// how many it replaced (0 if there were fewer than two to merge, or
// another consolidation got there first).
//
// Which packs: all of them, unless the largest is at least KeepLargeRatio
// times the size of the rest together; then only the rest, and the large
// pack stays as it is (rewriting a pack of ten million objects
// to take in a few small ones cost as much as the push that made it,
// every day). Leaving it loses nothing in space: a merged pack keeps
// every object of the packs it merges, reachable or not.
//
// The new pack is written as a full clone is (every object of the packs
// merged once, stored entries copied, no history walked), streamed into
// the same indexing and upload a push uses, so memory stays bounded at
// any size. Then one compare-and-swap replaces exactly the packs read,
// keeping any pushed since and the large pack if kept, and records the
// replaced ones as retired: garbage collection spares them for
// manifest.GCGrace, for the requests that opened before and may still
// read them (specs/PackRetire.tla). If the packs read are no longer all
// listed, nothing is listed, and the new pack is garbage.
func (r *Repos) Consolidate(ctx context.Context, name string) (int, error) {
	release, err := r.Admit(ctx, Push)
	if err != nil {
		return 0, err
	}
	defer release()
	snap, err := r.Open(ctx, name)
	if err != nil {
		return 0, err
	}
	defer snap.Close()
	snap.Storer.mu.RLock()
	all := slices.Clone(snap.Storer.packs)
	snap.Storer.mu.RUnlock()
	merge := choosePacks(all)
	if len(merge) < 2 {
		return 0, nil
	}
	from := make([]string, len(merge))
	for i, p := range merge {
		from[i] = p.name
	}

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(snap.writePacks(pw, merge, func(string, int64, int64) {})) }()
	pack, start, err := snap.WritePack(ctx, pr)
	pr.CloseWithError(errConsolidationEnded) // stop the writer if indexing stopped early
	if errors.Is(err, errSamePack) {
		// The packs held nothing beyond the one already listed whose
		// bytes these are; leave them to the next consolidation.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	_, err = manifest.UpdateSince(ctx, r.Store, name, start, r.now, func(m *manifest.Manifest) error {
		for _, p := range from {
			if !slices.Contains(m.Packs, p) {
				return errPacksChanged
			}
		}
		packs := placeMerged(m.Packs, from, pack)
		m.Retire(from, r.now()) // records them retired, and takes them off the list
		m.Packs = packs
		return nil
	})
	if errors.Is(err, errPacksChanged) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return len(from), nil
}

// choosePacks picks the packs to merge, of a snapshot's (newest first):
// all of them, or all but the largest if it is at least KeepLargeRatio
// times the rest together.
func choosePacks(packs []*readPack) []*readPack {
	if len(packs) < 2 {
		return packs
	}
	large := slices.MaxFunc(packs, func(a, b *readPack) int { return cmpInt64(a.sp.desc.Size, b.sp.desc.Size) })
	var rest int64
	for _, p := range packs {
		if p != large {
			rest += p.sp.desc.Size
		}
	}
	if large.sp.desc.Size < KeepLargeRatio*rest {
		return packs
	}
	return slices.DeleteFunc(slices.Clone(packs), func(p *readPack) bool { return p == large })
}

// placeMerged returns the manifest's pack list with the packs merged
// replaced by the new one: where the newest of them was, so packs pushed
// since stay ahead of it and a kept large pack (older, holding older
// history) stays behind it. Packs are looked up in this order.
func placeMerged(packs, merged []string, pack string) []string {
	out := make([]string, 0, len(packs)-len(merged)+1)
	placed := false
	for _, p := range packs {
		if slices.Contains(merged, p) {
			if !placed {
				out = append(out, pack)
				placed = true
			}
			continue
		}
		out = append(out, p)
	}
	if !placed {
		out = append(out, pack)
	}
	return out
}
