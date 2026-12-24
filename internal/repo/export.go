package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/store"
)

// ExportReport is what Export wrote.
type ExportReport struct {
	Repo     string    `json:"repo"`
	Dir      string    `json:"dir"`
	OK       bool      `json:"ok"`
	Packs    int       `json:"packs"`
	Refs     int       `json:"refs"`
	Problems []Problem `json:"problems"`
}

// Export writes a repository to dir, which must be empty or not exist, as a
// bare Git repository: its packs as they were pushed, their indexes, its
// refs and HEAD. Git alone can then clone it, check it (git fsck) or push it
// elsewhere.
//
// It reads only what it copies and writes nothing to the store. It carries
// on past damage, as whoever needs an export may need what is left: a pack
// whose bytes do not match its checksum is written as pack-<checksum>.damaged,
// which Git ignores, and an index that is missing or damaged is left out,
// for `git index-pack` to make. Each is reported.
func (r *Repos) Export(ctx context.Context, name, dir string) (*ExportReport, error) {
	m, f, err := r.stored(ctx, name)
	if err != nil {
		return nil, err
	}
	if es, err := os.ReadDir(dir); err == nil && len(es) > 0 {
		return nil, fmt.Errorf("%s is not empty", dir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	packDir := filepath.Join(dir, "objects", "pack")
	for _, d := range []string{packDir, filepath.Join(dir, "objects", "info"), filepath.Join(dir, "refs", "heads"), filepath.Join(dir, "refs", "tags")} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			return nil, err
		}
	}

	rep := &ExportReport{Repo: name, Dir: dir, Problems: []Problem{}}
	problem := func(object, format string, args ...any) {
		rep.Problems = append(rep.Problems, Problem{Object: object, Problem: fmt.Sprintf(format, args...)})
	}
	for _, pack := range m.Packs {
		checksum, upload, ok := splitPackName(pack)
		if !ok || len(checksum) != f.HexSize() {
			problem(manifest.Key(name), "it lists %q, which is not the name of a %s pack", pack, f)
			continue
		}
		base := filepath.Join(packDir, "pack-"+checksum)
		if _, err := os.Stat(base + ".pack"); err == nil {
			continue // the same pack, uploaded twice
		}
		sizes, err := r.chunkSizes(ctx, name, upload)
		if err != nil {
			return nil, err
		}
		found := sizes[:0:0]
		for i, s := range sizes {
			if s < 0 {
				problem(manifest.ChunkKey(name, upload, i), "it is missing")
				break // nothing after a gap can be placed
			}
			found = append(found, s)
		}
		sum := &trailingSum{h: f.New(), n: f.Size()}
		in := newStoredInput(ctx, r, name, upload, found)
		err = writeFile(base+".tmp", func(w io.Writer) error { _, err := io.Copy(io.MultiWriter(w, sum), in); return err })
		in.Close()
		if err != nil {
			return nil, err
		}
		if got := sum.checksum(); got != checksum {
			problem(manifest.ChunkPrefix(name, upload), "the pack's bytes do not match its checksum; they are in %s.damaged", base)
			if err := os.Rename(base+".tmp", base+".damaged"); err != nil {
				return nil, err
			}
			continue
		}
		if err := os.Rename(base+".tmp", base+".pack"); err != nil {
			return nil, err
		}
		rep.Packs++
		wrong, err := r.exportIndex(ctx, manifest.PackKey(name, pack, "idx"), base+".idx", checksum, f)
		if err != nil {
			return nil, err
		}
		if wrong != "" {
			problem(manifest.PackKey(name, pack, "idx"), "%s; make one with: git index-pack %s.pack", wrong, base)
		}
	}

	config := "[core]\n\trepositoryformatversion = 0\n\tbare = true\n"
	if f != oid.SHA1 {
		config = "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectFormat = " + f.String() + "\n"
	}
	head := m.Head
	if head == "" {
		head = "refs/heads/main"
	}
	var refs strings.Builder
	for _, ref := range sortedKeys(m.Refs) {
		id, err := oid.Parse(f, m.Refs[ref])
		if err != nil || !validRefName(ref) {
			problem(ref, "it names %q, which cannot be written", m.Refs[ref])
			continue
		}
		fmt.Fprintf(&refs, "%s %s\n", id, ref)
		rep.Refs++
	}
	for file, text := range map[string]string{"config": config, "packed-refs": refs.String(), "HEAD": "ref: " + head + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o666); err != nil {
			return nil, err
		}
	}
	rep.OK = len(rep.Problems) == 0
	return rep, nil
}

// exportIndex copies a pack's stored index to file, unless it is missing or
// does not hold together, which wrong then says.
func (r *Repos) exportIndex(ctx context.Context, key, file, checksum string, f oid.Format) (wrong string, err error) {
	rc, _, err := r.Store.Get(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return "it is missing", nil
	}
	if err != nil {
		return "", &StoreError{fmt.Errorf("reading %s: %w", key, err)}
	}
	defer rc.Close()
	// An index ends in its pack's checksum, then its own.
	sum := &trailingSum{h: f.New(), n: f.Size()}
	last := &lastBytes{n: 2 * f.Size()}
	if err := writeFile(file, func(w io.Writer) error {
		_, err := io.Copy(io.MultiWriter(w, sum, last), rc)
		return err
	}); err != nil {
		return "", err
	}
	if sum.checksum() == "" || !strings.HasPrefix(fmt.Sprintf("%x", last.b), checksum) {
		return "it is damaged", os.Remove(file)
	}
	return "", nil
}

func writeFile(name string, write func(io.Writer) error) error {
	w, err := os.Create(name)
	if err != nil {
		return err
	}
	err = write(w)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return err
}

// lastBytes keeps the last n bytes written to it.
type lastBytes struct {
	n int
	b []byte
}

func (l *lastBytes) Write(p []byte) (int, error) {
	l.b = append(l.b, p[max(0, len(p)-l.n):]...)
	l.b = append(l.b[:0], l.b[max(0, len(l.b)-l.n):]...)
	return len(p), nil
}

// trailingSum checks bytes that end in the hash of all those before, as
// Git's packs and indexes do.
type trailingSum struct {
	h    hash.Hash
	n    int
	held []byte // the last bytes, up to n, not yet hashed
}

func (t *trailingSum) Write(p []byte) (int, error) {
	t.held = append(t.held, p...)
	if k := len(t.held) - t.n; k > 0 {
		t.h.Write(t.held[:k])
		t.held = append(t.held[:0], t.held[k:]...)
	}
	return len(p), nil
}

// checksum returns the hash in hex, or "" if the bytes do not end in it.
func (t *trailingSum) checksum() string {
	if len(t.held) != t.n || !bytes.Equal(t.h.Sum(nil), t.held) {
		return ""
	}
	return fmt.Sprintf("%x", t.held)
}
