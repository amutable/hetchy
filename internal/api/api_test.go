package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pb33f/libopenapi"
	validator "github.com/pb33f/libopenapi-validator"

	apispec "github.com/amutable/hetchy/api"
	"github.com/amutable/hetchy/internal/api"
	"github.com/amutable/hetchy/internal/githttp"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

// client calls the API and checks every request and response against
// api/openapi.yaml.
type client struct {
	t    *testing.T
	base string
	v    validator.Validator
}

var (
	specOnce sync.Once
	specDoc  libopenapi.Document
	specErr  error
)

func newClient(t *testing.T, s store.Store) *client {
	return newClientFor(t, &api.Handler{Repos: &repo.Repos{Store: s}})
}

// newClientFor serves h (and Git, on the same repositories).
func newClientFor(t *testing.T, h *api.Handler) *client {
	specOnce.Do(func() { specDoc, specErr = libopenapi.NewDocument(apispec.OpenAPI) })
	if specErr != nil {
		t.Fatal(specErr)
	}
	v, errs := validator.NewValidator(specDoc)
	if len(errs) > 0 {
		t.Fatalf("loading the OpenAPI document: %v", errs)
	}
	if ok, verrs := v.ValidateDocument(); !ok {
		for _, e := range verrs {
			t.Errorf("api/openapi.yaml: %s: %s", e.Message, e.Reason)
		}
		t.FailNow()
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", h)
	mux.Handle("/", &githttp.Handler{Repos: h.Repos})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &client{t: t, base: srv.URL, v: v}
}

type response struct {
	status int
	body   []byte
	header http.Header
}

func (r response) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, r.body)
	}
	return m
}

func (r response) code() string {
	var e struct{ Error struct{ Code string } }
	json.Unmarshal(r.body, &e)
	return e.Error.Code
}

func (c *client) do(method, path string, body any, header map[string]string) response {
	c.t.Helper()
	var raw []byte
	contentType := ""
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			c.t.Fatal(err)
		}
		contentType = "application/json"
	}
	return c.doRaw(method, path, contentType, raw, header)
}

// doRaw sends raw as the body, of contentType if not empty.
func (c *client) doRaw(method, path, contentType string, raw []byte, header map[string]string) response {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(raw))
	if err != nil {
		c.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}

	// Validate the exchange against the OpenAPI document.
	vreq, _ := http.NewRequest(method, c.base+path, bytes.NewReader(raw))
	vreq.Header = req.Header.Clone()
	resp.Body = io.NopCloser(bytes.NewReader(out))
	if ok, errs := c.v.ValidateHttpRequestResponse(vreq, resp); !ok {
		for _, e := range errs {
			c.t.Errorf("%s %s (%d) violates api/openapi.yaml: %s: %s %v", method, path, resp.StatusCode, e.Message, e.Reason, schemaErrs(e))
		}
	}
	return response{status: resp.StatusCode, body: out, header: resp.Header}
}

func schemaErrs(e interface{ Error() string }) string { return "" }

func repoPath(name, op string) string {
	return "/api/v1/repos/" + url.PathEscape(name) + "/" + op
}

var author = map[string]string{"name": "Ada", "email": "ada@example.com"}

func put(path, content string) map[string]string {
	return map[string]string{"op": "put", "path": path, "content": content}
}

func TestCommitAndRead(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		c := newClient(t, s)
		name := "team/project"

		// Creating the repository, conditional on the branch not existing.
		r := c.do("POST", repoPath(name, "commits"), map[string]any{
			"branch": "main", "expectedHead": nil, "message": "first",
			"author": author,
			"changes": []any{
				put("README.md", "hello\n"),
				put("src/a.go", "package a\n"),
				map[string]string{"op": "put", "path": "bin/run", "content": base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\n")), "encoding": "base64", "mode": "100755"},
			},
		}, nil)
		if r.status != http.StatusCreated {
			t.Fatalf("create: %d %s", r.status, r.body)
		}
		first := r.json(t)
		if first["created"] != true || first["parent"] != nil {
			t.Fatalf("create result %v", first)
		}
		c1 := first["commit"].(string)

		// A second commit, conditional on the first.
		r = c.do("POST", repoPath(name, "commits"), map[string]any{
			"branch": "main", "expectedHead": c1, "message": "second", "author": author,
			"changes": []any{put("src/b.go", "package b\n"), map[string]string{"op": "delete", "path": "README.md"}},
		}, nil)
		if r.status != http.StatusCreated {
			t.Fatalf("second: %d %s", r.status, r.body)
		}
		c2 := r.json(t)["commit"].(string)

		// Resolve every form of commit-ish.
		for rev, want := range map[string]string{
			"HEAD": c2, "main": c2, "refs/heads/main": c2, "main~1": c1, "HEAD^": c1,
			c2: c2, c1[:7]: c1, "main^0": c2,
		} {
			r := c.do("GET", repoPath(name, "resolve")+"?rev="+url.QueryEscape(rev), nil, nil)
			if r.status != 200 || r.json(t)["commit"] != want {
				t.Errorf("resolve %s: %d %s, want %s", rev, r.status, r.body, want)
			}
		}
		for _, rev := range []string{"nope", "main~5", "ffffffff"} {
			if r := c.do("GET", repoPath(name, "resolve")+"?rev="+rev, nil, nil); r.status != 404 {
				t.Errorf("resolve %s: %d %s, want 404", rev, r.status, r.body)
			}
		}

		// Trees.
		r = c.do("GET", repoPath(name, "tree")+"?recursive=true", nil, nil)
		var paths []string
		for _, e := range r.json(t)["entries"].([]any) {
			paths = append(paths, e.(map[string]any)["path"].(string))
		}
		if fmt.Sprint(paths) != "[bin bin/run src src/a.go src/b.go]" {
			t.Fatalf("recursive tree %v", paths)
		}
		r = c.do("GET", repoPath(name, "tree")+"?path=src&rev="+c1, nil, nil)
		if n := len(r.json(t)["entries"].([]any)); n != 1 {
			t.Fatalf("src at first commit has %d entries", n)
		}
		if r := c.do("GET", repoPath(name, "tree")+"?path=src/a.go", nil, nil); r.status != 422 {
			t.Errorf("tree of a file: %d", r.status)
		}

		// Blobs.
		r = c.do("GET", repoPath(name, "blob")+"?path=src/b.go", nil, nil)
		if r.status != 200 || string(r.body) != "package b\n" || r.header.Get("X-Hetchy-Commit") != c2 {
			t.Fatalf("blob: %d %q %v", r.status, r.body, r.header)
		}
		r = c.do("GET", repoPath(name, "blob")+"?path=bin/run&format=json", nil, nil)
		if m := r.json(t); m["mode"] != "100755" || m["content"] != base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\n")) {
			t.Fatalf("json blob %v", m)
		}
		if r := c.do("GET", repoPath(name, "blob")+"?path=README.md", nil, nil); r.status != 404 {
			t.Errorf("deleted file: %d", r.status)
		}
		if r := c.do("GET", repoPath(name, "blob")+"?path=README.md&rev="+c1, nil, nil); r.status != 200 || string(r.body) != "hello\n" {
			t.Errorf("file at first commit: %d %q", r.status, r.body)
		}

		// What the API wrote, Git reads.
		dst := filepath.Join(t.TempDir(), "clone")
		testenv.Git(t, "", "clone", "-q", c.base+"/"+name+".git", dst)
		testenv.Git(t, dst, "fsck", "--strict")
		if got := testenv.Git(t, dst, "rev-parse", "HEAD"); got != c2 {
			t.Fatalf("cloned HEAD %s, want %s", got, c2)
		}
		if mode := testenv.Git(t, dst, "ls-files", "-s", "bin/run"); !strings.HasPrefix(mode, "100755") {
			t.Fatalf("bin/run mode %q", mode)
		}
	})
}

func TestConditionalAndIdempotent(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		c := newClient(t, s)
		commit := func(body map[string]any, hdr map[string]string) response {
			body["author"] = author
			if body["message"] == nil {
				body["message"] = "m"
			}
			return c.do("POST", repoPath("r", "commits"), body, hdr)
		}
		r := commit(map[string]any{"branch": "main", "changes": []any{put("f", "1")}}, nil)
		base := r.json(t)["commit"].(string)

		// The branch must not exist: it does.
		r = commit(map[string]any{"branch": "main", "expectedHead": nil, "changes": []any{put("f", "x")}}, nil)
		if r.status != 409 || r.code() != "conflict" || r.json(t)["error"].(map[string]any)["currentHead"] != base {
			t.Fatalf("create over existing: %d %s", r.status, r.body)
		}

		// Read, someone else commits, then a conditional write on what was read.
		r = commit(map[string]any{"branch": "main", "changes": []any{put("f", "2")}}, nil)
		moved := r.json(t)["commit"].(string)
		r = commit(map[string]any{"branch": "main", "expectedHead": base, "changes": []any{put("g", "x")}}, nil)
		if r.status != 409 || r.json(t)["error"].(map[string]any)["currentHead"] != moved {
			t.Fatalf("stale conditional write: %d %s", r.status, r.body)
		}

		// Idempotent, conditional: the first succeeds, its retry returns the
		// same commit even though the branch has moved to it.
		body := func() map[string]any {
			return map[string]any{"branch": "main", "expectedHead": moved, "changes": []any{put("h", "1")}}
		}
		hdr := map[string]string{"Idempotency-Key": "k1"}
		r1 := commit(body(), hdr)
		r2 := commit(body(), hdr)
		if r1.status != 201 || r2.status != 200 {
			t.Fatalf("idempotent retry: %d then %d (%s)", r1.status, r2.status, r2.body)
		}
		a, b := r1.json(t), r2.json(t)
		if a["commit"] != b["commit"] || a["tree"] != b["tree"] || a["parent"] != b["parent"] || b["replayed"] != true {
			t.Fatalf("retry returned %v, first %v", b, a)
		}
		// The key in the body works the same, and reuse on another branch is refused.
		r = commit(map[string]any{"branch": "other", "idempotencyKey": "k1", "changes": []any{put("x", "1")}}, nil)
		if r.status != 422 || r.code() != "idempotency_key_reused" {
			t.Fatalf("key reuse: %d %s", r.status, r.body)
		}

		// Nothing to commit.
		r = commit(map[string]any{"branch": "main", "changes": []any{put("f", "2")}}, nil)
		if r.status != 422 || r.code() != "nothing_to_commit" {
			t.Fatalf("no-op commit: %d %s", r.status, r.body)
		}
	})
}

// A git push moving the branch after the caller read it: a conditional
// commit on what was read is refused with the pushed head, and the commit
// that was read still reads as it did.
func TestPushMovesBranch(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		c := newClient(t, s)
		r := c.do("POST", repoPath("r", "commits"), map[string]any{
			"branch": "main", "message": "first", "author": author, "changes": []any{put("f", "api\n")},
		}, nil)
		read := r.json(t)["commit"].(string)

		// Someone pushes on top of it.
		dst := filepath.Join(t.TempDir(), "clone")
		testenv.Git(t, "", "clone", "-q", c.base+"/r.git", dst)
		pushed := testenv.Commit(t, dst, "pushed", map[string]string{"f": "push\n"})
		testenv.Git(t, dst, "push", "-q", "origin", "main")

		r = c.do("POST", repoPath("r", "commits"), map[string]any{
			"branch": "main", "expectedHead": read, "message": "m", "author": author,
			"changes": []any{put("g", "x")},
		}, nil)
		if r.status != 409 || r.json(t)["error"].(map[string]any)["currentHead"] != pushed {
			t.Fatalf("conditional commit after a push: %d %s, want 409 with head %s", r.status, r.body, pushed)
		}

		if r := c.do("GET", repoPath("r", "resolve")+"?rev=main", nil, nil); r.json(t)["commit"] != pushed {
			t.Fatalf("main resolves to %v, pushed %s", r.json(t)["commit"], pushed)
		}
		r = c.do("GET", repoPath("r", "blob")+"?path=f&rev="+read, nil, nil)
		if r.status != 200 || string(r.body) != "api\n" || r.header.Get("X-Hetchy-Commit") != read {
			t.Fatalf("the commit read before the push: %d %q %v", r.status, r.body, r.header)
		}
	})
}

// Concurrent requests with one idempotency key make exactly one commit;
// concurrent conditional requests on one head let exactly one through.
func TestConcurrentCommits(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		c := newClient(t, s)
		r := c.do("POST", repoPath("r", "commits"), map[string]any{
			"branch": "main", "message": "base", "author": author, "changes": []any{put("f", "0")},
		}, nil)
		base := r.json(t)["commit"].(string)

		run := func(n int, body func(i int) map[string]any, hdr map[string]string) []response {
			out := make([]response, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					out[i] = c.do("POST", repoPath("r", "commits"), body(i), hdr)
				}()
			}
			wg.Wait()
			return out
		}

		const n = 6
		same := run(n, func(int) map[string]any {
			return map[string]any{"branch": "main", "message": "once", "author": author, "changes": []any{put("once", "1")}}
		}, map[string]string{"Idempotency-Key": "same"})
		commits := map[any]bool{}
		for _, r := range same {
			if r.status != 201 && r.status != 200 {
				t.Fatalf("duplicate request: %d %s", r.status, r.body)
			}
			commits[r.json(t)["commit"]] = true
		}
		if len(commits) != 1 {
			t.Fatalf("%d duplicate requests made %d commits", n, len(commits))
		}
		var head string
		for k := range commits {
			head = k.(string)
		}
		log := c.do("GET", repoPath("r", "resolve")+"?rev=main~1", nil, nil)
		if log.json(t)["commit"] != base {
			t.Fatal("the duplicated commit is not directly on base")
		}

		cond := run(n, func(i int) map[string]any {
			return map[string]any{"branch": "main", "expectedHead": head, "message": "race", "author": author,
				"changes": []any{put("race", fmt.Sprint(i))}}
		}, nil)
		won := 0
		for _, r := range cond {
			switch r.status {
			case 201:
				won++
			case 409:
			default:
				t.Fatalf("conditional race: %d %s", r.status, r.body)
			}
		}
		if won != 1 {
			t.Fatalf("%d of %d conditional commits on one head succeeded", won, n)
		}
	})
}

// With enough objects, some 4-digit prefix is shared; resolving it must be
// refused as ambiguous rather than picking one.
func TestAmbiguousAbbreviation(t *testing.T) {
	s, _ := testenv.Backends()[0].New(t)
	c := newClient(t, s)
	var changes []any
	for i := range 1500 {
		changes = append(changes, put(fmt.Sprintf("f%04d", i), fmt.Sprint(i)))
	}
	if r := c.do("POST", repoPath("r", "commits"), map[string]any{
		"branch": "main", "message": "many", "author": author, "changes": changes,
	}, nil); r.status != 201 {
		t.Fatalf("commit: %d %s", r.status, r.body)
	}
	r := c.do("GET", repoPath("r", "tree"), nil, nil)
	seen := map[string]bool{}
	prefix := ""
	for _, e := range r.json(t)["entries"].([]any) {
		p := e.(map[string]any)["id"].(string)[:4]
		if seen[p] {
			prefix = p
			break
		}
		seen[p] = true
	}
	if prefix == "" {
		t.Skip("no shared 4-digit prefix among 1500 blobs")
	}
	if r := c.do("GET", repoPath("r", "resolve")+"?rev="+prefix, nil, nil); r.status != 422 || !strings.Contains(string(r.body), "ambiguous") {
		t.Fatalf("ambiguous %s: %d %s", prefix, r.status, r.body)
	}
}

func TestGCEndpoints(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		c := newClient(t, s)
		for _, n := range []string{"a", "team/b"} {
			if r := c.do("POST", repoPath(n, "commits"), map[string]any{
				"branch": "main", "message": "m", "author": author, "changes": []any{put("f", n)},
			}, nil); r.status != 201 {
				t.Fatalf("commit: %d %s", r.status, r.body)
			}
		}
		r := c.do("POST", repoPath("team/b", "gc"), nil, nil)
		if m := r.json(t); r.status != 200 || m["listed"] != float64(1) {
			t.Fatalf("gc team/b: %d %s", r.status, r.body)
		}
		r = c.do("POST", "/api/v1/gc", nil, nil)
		if r.status != 200 || len(r.json(t)["repos"].([]any)) != 2 {
			t.Fatalf("gc all: %d %s", r.status, r.body)
		}
	})
}

func TestBadRequests(t *testing.T) {
	s, _ := testenv.Backends()[0].New(t)
	c := newClient(t, s)
	for _, tc := range []struct {
		body   map[string]any
		status int
	}{
		{map[string]any{"branch": "main", "message": "m", "author": author, "changes": []any{put("../x", "1")}}, 422},
		{map[string]any{"branch": "bad..name", "message": "m", "author": author, "changes": []any{put("x", "1")}}, 422},
		{map[string]any{"branch": "main", "message": "m", "author": author, "changes": []any{map[string]string{"op": "delete", "path": "nope"}}}, 422},
	} {
		if r := c.do("POST", repoPath("r", "commits"), tc.body, nil); r.status != tc.status {
			t.Errorf("%v: %d %s, want %d", tc.body, r.status, r.body, tc.status)
		}
	}
	// Reads of a repository that does not exist.
	if r := c.do("GET", repoPath("missing", "resolve"), nil, nil); r.status != 404 {
		t.Errorf("missing repository: %d", r.status)
	}
}

// Every endpoint answers for a repository a newer Hetchy has written with
// 503 and what must be done, as the contract documents.
func TestNewerFormat(t *testing.T) {
	s, _ := testenv.Backends()[0].New(t)
	if _, err := s.Put(context.Background(), manifest.Key("team/r"), strings.NewReader(`{"format":2}`), store.Condition{}); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, s)
	body := map[string]any{"branch": "main", "message": "m", "author": author, "changes": []any{put("f", "1")}}
	for _, r := range []response{
		c.do("GET", repoPath("team/r", "resolve"), nil, nil),
		c.do("GET", repoPath("team/r", "tree"), nil, nil),
		c.do("GET", repoPath("team/r", "blob")+"?path=f", nil, nil),
		c.do("POST", repoPath("team/r", "commits"), body, nil),
		c.do("POST", repoPath("team/r", "gc"), nil, nil),
		c.do("POST", "/api/v1/gc", nil, nil),
	} {
		if r.status != 503 || r.code() != "unavailable" ||
			!strings.Contains(string(r.body), `repository \"team/r\" was written by a newer version of Hetchy than this server; the server must be updated`) {
			t.Errorf("%d %s", r.status, r.body)
		}
	}
}
