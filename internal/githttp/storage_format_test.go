package githttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

func makeNewer(t *testing.T, s store.Store) {
	t.Helper()
	if _, err := s.Put(context.Background(), manifest.Key("r"), strings.NewReader(`{"format":2}`), store.Condition{}); err != nil {
		t.Error(err)
	}
}

// What git shows its user of a repository a newer Hetchy has written: one
// line saying the server must be updated, when the ref listing is refused,
// and when only the request for the pack is (the listing came from a newer
// instance), before a push's pack is read or once progress has begun. The
// log has the formats.
func TestNewerFormatMessage(t *testing.T) {
	const says = `hetchy: repository "r" was written by a newer version of Hetchy than this server; the server must be updated`
	for _, c := range []struct {
		name string
		args []string
		// at is the request before which the manifest becomes newer.
		at string
		// late: it becomes newer once the push's pack is stored.
		late bool
		want string
	}{
		{name: "clone", args: []string{"clone", "URL", "DIR"}, at: "/info/refs", want: "remote: " + says},
		{name: "push", args: []string{"push", "URL", "main"}, at: "/info/refs", want: "remote: " + says},
		{name: "clone, pack request, v2", args: []string{"clone", "URL", "DIR"}, at: "/git-upload-pack", want: "remote error: " + says},
		{name: "clone, pack request, v0", args: []string{"-c", "protocol.version=0", "clone", "URL", "DIR"}, at: "/git-upload-pack", want: "remote error: " + says},
		{name: "push, pack request", args: []string{"push", "URL", "main"}, at: "/git-receive-pack", want: says},
		{name: "push, after its pack", args: []string{"push", "--progress", "URL", "main"}, late: true, want: says},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := memstore.New()
			late := &newerAfterPack{Store: s, t: t}
			var log bytes.Buffer
			h := &Handler{Repos: &repo.Repos{Store: late}, Log: slog.New(slog.NewTextHandler(&log, nil))}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.at != "" && strings.HasSuffix(r.URL.Path, c.at) && r.Header.Get("X-Setup") == "" {
					makeNewer(t, s)
				}
				h.ServeHTTP(w, r)
			}))
			url := srv.URL + "/r.git"
			src := testenv.GitRepo(t)
			testenv.Commit(t, src, "one", map[string]string{"f": "1"})
			testenv.Git(t, src, "-c", "http.extraHeader=X-Setup: 1", "push", "-q", url, "main")
			testenv.Commit(t, src, "two", map[string]string{"f": "2"})
			late.on.Store(c.late)

			args := append([]string{}, c.args...)
			for i, a := range args {
				switch a {
				case "URL":
					args[i] = url
				case "DIR":
					args[i] = filepath.Join(t.TempDir(), "c")
				}
			}
			out, err := testenv.TryGit(t, src, args...)
			srv.Close() // the log is written
			if err == nil {
				t.Fatalf("git succeeded:\n%s", out)
			}
			if strings.Count(out, says) != 1 || !strings.Contains(out, c.want) {
				t.Errorf("git did not say %q once; it said:\n%s", c.want, out)
			}
			if strings.Contains(out, "nothing was changed") || strings.Contains(out, "storage format") {
				t.Errorf("git said more than it should:\n%s", out)
			}
			if !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), "storage format 2, and this server reads up to 1") {
				t.Errorf("the log lacks the detail:\n%s", log.String())
			}
			if b, _, _ := store.ReadAll(context.Background(), s, manifest.Key("r")); string(b) != `{"format":2}` {
				t.Errorf("the manifest became %s", b)
			}
		})
	}
}

// newerAfterPack is a store in which a newer server writes the manifest just
// after a push has stored its pack.
type newerAfterPack struct {
	store.Store
	t  *testing.T
	on atomic.Bool
}

func (s *newerAfterPack) Put(ctx context.Context, key string, r io.Reader, c store.Condition) (store.Object, error) {
	o, err := s.Store.Put(ctx, key, r, c)
	if s.on.Load() && strings.HasSuffix(key, ".chunks") {
		makeNewer(s.t, s.Store)
	}
	return o, err
}

// A client that does not read the side band is answered with an ERR line.
func TestNewerFormatNoSideband(t *testing.T) {
	s := memstore.New()
	makeNewer(t, s)
	zero, id := strings.Repeat("0", 40), strings.Repeat("1", 40)
	line := fmt.Sprintf("%s %s refs/heads/main\x00report-status", zero, id)
	req := httptest.NewRequest("POST", "/r.git/git-receive-pack", strings.NewReader(fmt.Sprintf("%04x%s0000", len(line)+4, line)))
	rec := httptest.NewRecorder()
	(&Handler{Repos: &repo.Repos{Store: s}, Log: slog.New(slog.DiscardHandler)}).ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `ERR hetchy: repository "r" was written by a newer version of Hetchy`) {
		t.Fatalf("%d %q", rec.Code, rec.Body)
	}
}
