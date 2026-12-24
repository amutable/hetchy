package repo

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/amutable/hetchy/internal/gitobj"
	"github.com/amutable/hetchy/internal/oid"
)

// A pack's commit graph, `.graph`, holds what walking history needs of each
// of the pack's commits: its root tree, commit time and parents, sorted by
// id with a fanout table, as Git's commit-graph is. Painting a fetch, and
// every other walk, then reads small fixed records from one object, which a
// fresh instance reads whole or by block, instead of looking each commit
// up in the pack's index (scattered over a large one) and inflating it.
//
// After a header naming the pack (header.go) and a fanout table of 256 big-endian
// 32-bit counts, one record per commit:
//
//	id | tree | commit time int64 | parent count uint32 | parent 1 | parent 2
//
// all big-endian, ids of the pack's object format's length (unused parent
// slots zero). Parents are ids, not positions, since a pushed pack's
// commits mostly have parents in older packs. A commit with more than two
// parents (an octopus merge), or whose headers are too long to capture
// while indexing, is left out: walks read it from the pack.

var graphMagic = []byte("HGRF")

const graphVersion = 1

func graphHeaderLen(f oid.Format) int64 { return int64(headerLen(f)) }

func graphRecLen(f oid.Format) int { return 4*f.Size() + 12 }

const graphFanoutLen = 256 * 4

// maxGraphParents is the most parents a commit in a graph has.
const maxGraphParents = 2

// commitHeadCap is how much of a commit indexing keeps to parse for its
// graph record: its headers (tree, parents, author, committer) come first
// and are far shorter.
const commitHeadCap = 64 << 10

// graphRecord is one commit of a graph.
type graphRecord struct {
	id, tree oid.ID
	when     int64 // the committer's time, in Unix seconds
	parents  []oid.ID
}

func (g *graphRecord) put(b []byte, f oid.Format) {
	n := f.Size()
	clear(b)
	copy(b, g.id.Raw())
	copy(b[n:], g.tree.Raw())
	binary.BigEndian.PutUint64(b[2*n:], uint64(g.when))
	binary.BigEndian.PutUint32(b[2*n+8:], uint32(len(g.parents)))
	for i, p := range g.parents {
		copy(b[2*n+12+i*n:], p.Raw())
	}
}

func (g *graphRecord) get(b []byte, f oid.Format) error {
	n := f.Size()
	g.id = oid.MustFromBytes(f, b[:n])
	g.tree = oid.MustFromBytes(f, b[n:2*n])
	g.when = int64(binary.BigEndian.Uint64(b[2*n:]))
	np := binary.BigEndian.Uint32(b[2*n+8:])
	if np > maxGraphParents {
		return fmt.Errorf("commit graph record of %s claims %d parents", g.id, np)
	}
	g.parents = make([]oid.ID, np)
	for i := range g.parents {
		g.parents[i] = oid.MustFromBytes(f, b[2*n+12+i*n:2*n+12+(i+1)*n])
	}
	return nil
}

// commit returns the record as a commit: its id, tree, parents and
// committer time (in UTC; the zone is not kept). It has no author or
// message: walks need neither.
func (g *graphRecord) commit() *gitobj.Commit {
	return &gitobj.Commit{
		ID: g.id, Tree: g.tree, Parents: g.parents,
		Committer: gitobj.Signature{When: time.Unix(g.when, 0).UTC()},
	}
}

// graphRecordOf parses a commit for its graph record. head is the start of
// the commit (all of it if whole): a record is made only if it holds every
// header, and the commit has at most two parents.
func graphRecordOf(f oid.Format, id oid.ID, head []byte, whole bool) (graphRecord, bool) {
	if !whole && !bytes.Contains(head, []byte("\n\n")) {
		return graphRecord{}, false
	}
	c, err := gitobj.ParseCommit(f, head)
	if err != nil || len(c.Parents) > maxGraphParents {
		return graphRecord{}, false
	}
	return graphRecord{id: id, tree: c.Tree, when: c.Committer.When.Unix(), parents: c.Parents}, true
}

// cappedBuffer keeps the first commitHeadCap bytes written to it.
type cappedBuffer struct{ b []byte }

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := commitHeadCap - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// cmpGraph orders graph records by id.
func cmpGraph(n int) func(a, b []byte) int {
	return func(a, b []byte) int { return bytes.Compare(a[:n], b[:n]) }
}

// writeGraph writes the pack's commit graph to w, from its records sorted
// by id, read twice: once to count each first byte, once to write.
func (x *indexed) writeGraph(w io.Writer) error {
	f := x.checksum.Format()
	var fanout [256]uint32
	var count int64
	if err := x.graph.each(func(rec []byte) error {
		fanout[rec[0]]++
		count++
		return nil
	}); err != nil {
		return err
	}
	bw := bufio.NewWriterSize(w, 64<<10)
	bw.Write(putHeader(graphMagic, graphVersion, count, x.checksum))
	var cum uint32
	for _, c := range fanout {
		cum += c
		binary.Write(bw, binary.BigEndian, cum)
	}
	n := f.Size()
	var prev []byte
	err := x.graph.each(func(rec []byte) error {
		if prev != nil && bytes.Equal(prev, rec[:n]) {
			return &DuplicateObjectError{oid.MustFromBytes(f, rec[:n])}
		}
		prev = append(prev[:0], rec[:n]...)
		_, err := bw.Write(rec)
		return err
	})
	if err != nil {
		return err
	}
	return bw.Flush()
}

// graphSize is the length of a graph of count commits in format f.
func graphSize(count int64, f oid.Format) int64 {
	return graphHeaderLen(f) + graphFanoutLen + int64(graphRecLen(f))*count
}

// graphHead is what reading a graph in place needs: its fanout table.
type graphHead struct {
	fanout [256]uint32
	count  int64
	f      oid.Format
}

// loadGraphHead reads and checks a commit graph of format f: it must be
// size bytes long, name the pack whose checksum is given, and have a
// sorted fanout table that counts its records.
func loadGraphHead(r *objectReader, checksum string, f oid.Format) (*graphHead, error) {
	if f.Size() == 0 {
		return nil, fmt.Errorf("commit graph of unknown object format %v", f)
	}
	hl := graphHeaderLen(f)
	if r.size < hl+graphFanoutLen {
		return nil, fmt.Errorf("commit graph of %d bytes is too short", r.size)
	}
	head, err := r.view(0, hl+graphFanoutLen)
	if err != nil {
		return nil, err
	}
	count, err := parseHeader(head, graphMagic, graphVersion, checksum, f)
	if err != nil {
		return nil, err
	}
	if graphSize(count, f) != r.size {
		return nil, fmt.Errorf("commit graph of %d bytes cannot hold %d commits", r.size, count)
	}
	g := &graphHead{count: count, f: f}
	for i := range g.fanout {
		g.fanout[i] = binary.BigEndian.Uint32(head[hl+int64(4*i):])
		if i > 0 && g.fanout[i] < g.fanout[i-1] {
			return nil, errors.New("commit graph fanout is not sorted")
		}
	}
	if int64(g.fanout[255]) != g.count {
		return nil, fmt.Errorf("commit graph fanout counts %d commits, its header %d", g.fanout[255], g.count)
	}
	return g, nil
}

// commitGraph is a pack's commit graph read in place.
type commitGraph struct {
	*graphHead
	r *objectReader
}

// find returns id's record, if the graph has it.
func (g *commitGraph) find(id oid.ID) (graphRecord, bool, error) {
	if g == nil || id.Format() != g.f {
		return graphRecord{}, false, nil
	}
	h := id.Raw()
	lo, hi := int64(0), int64(g.fanout[h[0]])
	if h[0] > 0 {
		lo = int64(g.fanout[h[0]-1])
	}
	rl := int64(graphRecLen(g.f))
	base := graphHeaderLen(g.f) + graphFanoutLen
	n := int64(g.f.Size())
	for lo < hi {
		mid := int64(uint64(lo+hi) >> 1)
		key, err := g.r.view(base+rl*mid, n)
		if err != nil {
			return graphRecord{}, false, err
		}
		switch c := bytes.Compare(key, h); {
		case c == 0:
			b, err := g.r.view(base+rl*mid, rl)
			if err != nil {
				return graphRecord{}, false, err
			}
			var rec graphRecord
			if err := rec.get(b, g.f); err != nil {
				return graphRecord{}, false, err
			}
			return rec, true, nil
		case c < 0:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return graphRecord{}, false, nil
}
