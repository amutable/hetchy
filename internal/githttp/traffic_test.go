package githttp

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// recordTraffic runs real git against Hetchy (pushes of every kind, then
// clones and fetches over protocol v2, shallow and partial) and returns the
// bodies git POSTed to each service, decompressed, as it sent them: fuzz
// seeds from real traffic.
func recordTraffic(tb testing.TB) (receive, upload [][]byte) {
	tb.Helper()
	h := &Handler{Repos: &repo.Repos{Store: memstore.New()}}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			raw := body
			if r.Header.Get("Content-Encoding") == "gzip" {
				if z, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
					raw, _ = io.ReadAll(z)
				}
			}
			mu.Lock()
			switch {
			case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
				receive = append(receive, raw)
			case strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
				upload = append(upload, raw)
			}
			mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	remote := srv.URL + "/r.git"

	src := testenv.GitRepo(tb)
	testenv.Commit(tb, src, "one", map[string]string{"a": "1", "d/b": "2"})
	testenv.Git(tb, src, "tag", "-a", "-m", "v1", "v1")
	testenv.Git(tb, src, "branch", "topic")
	testenv.Git(tb, src, "push", "-q", remote, "main", "topic", "v1")
	testenv.Commit(tb, src, "two", map[string]string{"a": "3"})
	testenv.Git(tb, src, "push", "-q", "--atomic", remote, "main")
	testenv.Git(tb, src, "push", "-q", remote, ":topic")
	testenv.Git(tb, src, "reset", "-q", "--hard", "HEAD~1")
	testenv.Commit(tb, src, "rewritten", map[string]string{"a": "4"})
	testenv.Git(tb, src, "push", "-q", "-f", remote, "main")

	tmp := tb.TempDir()
	full := filepath.Join(tmp, "full")
	testenv.Git(tb, "", "clone", "-q", remote, full)
	testenv.Git(tb, "", "clone", "-q", "--depth=1", remote, filepath.Join(tmp, "shallow"))
	testenv.Git(tb, "", "clone", "-q", "--filter=blob:none", remote, filepath.Join(tmp, "partial"))
	testenv.Commit(tb, src, "three", map[string]string{"c": "5"})
	testenv.Git(tb, src, "push", "-q", remote, "main")
	testenv.Git(tb, full, "fetch", "-q", "--tags", "origin")
	return receive, upload
}
