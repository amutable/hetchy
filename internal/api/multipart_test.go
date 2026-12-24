package api_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/amutable/hetchy/internal/api"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/testenv"
)

// part is one part of a multipart commit: its name and bytes.
type part struct {
	name string
	data []byte
}

// multipartBody encodes commit, as the first part, then parts.
func multipartBody(t *testing.T, commit any, parts ...part) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	j, err := json.Marshal(commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("commit", string(j)); err != nil {
		t.Fatal(err)
	}
	for _, p := range parts {
		w, err := mw.CreateFormFile(p.name, p.name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(p.data)
	}
	mw.Close()
	return mw.FormDataContentType(), buf.Bytes()
}

func random(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// A commit whose files come as they are takes files over the JSON limit,
// reads back byte for byte, and makes the same tree as the same commit in
// JSON.
func TestMultipartCommit(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		// A JSON body of 1 KiB at most, and uploads that spill to the
		// store after 4 KiB: the files below go both ways.
		c := newClientFor(t, &api.Handler{Repos: &repo.Repos{Store: s, SpillBytes: 16 << 10}, MaxBody: 1 << 10})
		big, small := random(t, 64<<10), []byte("#!/bin/sh\necho hi\n")
		date := "2026-01-01T00:00:00Z"
		who := map[string]any{"name": "Ada", "email": "ada@example.com", "date": date}
		commit := map[string]any{
			"branch": "main", "message": "files as they are", "author": who,
			"changes": []any{
				map[string]string{"op": "put", "path": "data/big.bin"},
				map[string]string{"op": "put", "path": "bin/run", "mode": "100755"},
			},
		}
		ct, body := multipartBody(t, commit, part{"data/big.bin", big}, part{"bin/run", small})
		r := c.doRaw("POST", repoPath("m", "commits"), ct, body, nil)
		if r.status != http.StatusCreated {
			t.Fatalf("multipart commit: %d %s", r.status, r.body)
		}
		tree := r.json(t)["tree"]
		for path, want := range map[string][]byte{"data/big.bin": big, "bin/run": small} {
			got := c.do("GET", repoPath("m", "blob")+"?path="+path, nil, nil)
			if got.status != 200 || !bytes.Equal(got.body, want) {
				t.Fatalf("%s read back: %d, %d bytes, want %d", path, got.status, len(got.body), len(want))
			}
		}

		// The same commit as JSON (with a body limit that allows it)
		// makes the same tree.
		cj := newClientFor(t, &api.Handler{Repos: &repo.Repos{Store: testenv.Prefixed(s, "json/")}})
		r = cj.do("POST", repoPath("m", "commits"), map[string]any{
			"branch": "main", "message": "files as they are", "author": who,
			"changes": []any{
				map[string]string{"op": "put", "path": "data/big.bin", "content": base64.StdEncoding.EncodeToString(big), "encoding": "base64"},
				map[string]string{"op": "put", "path": "bin/run", "content": string(small), "mode": "100755"},
			},
		}, nil)
		if r.status != http.StatusCreated {
			t.Fatalf("JSON commit: %d %s", r.status, r.body)
		}
		if got := r.json(t)["tree"]; got != tree {
			t.Fatalf("JSON commit's tree %v, multipart's %v", got, tree)
		}

		// The same request again, with an idempotency key, commits once.
		commit["idempotencyKey"] = "k1"
		commit["message"] = "again"
		commit["allowEmpty"] = true // the same files: the tree does not change
		ct, body = multipartBody(t, commit, part{"data/big.bin", big}, part{"bin/run", small})
		first := c.doRaw("POST", repoPath("m", "commits"), ct, body, nil)
		again := c.doRaw("POST", repoPath("m", "commits"), ct, body, nil)
		if first.status != http.StatusCreated || again.status != http.StatusOK ||
			first.json(t)["commit"] != again.json(t)["commit"] {
			t.Fatalf("idempotent repeat: %d then %d", first.status, again.status)
		}
	})
}

func TestMultipartRefusals(t *testing.T) {
	testenv.Run(t, func(t *testing.T, s store.Store) {
		c := newClientFor(t, &api.Handler{Repos: &repo.Repos{Store: s, MaxObjectBytes: 32 << 10}})
		who := map[string]string{"name": "Ada", "email": "ada@example.com"}
		commit := func(changes ...any) map[string]any {
			return map[string]any{"branch": "main", "message": "m", "author": who, "changes": changes}
		}
		putX := map[string]string{"op": "put", "path": "x"}
		for _, tc := range []struct {
			name   string
			commit any
			parts  []part
			status int
			code   string
		}{
			{"a put without its part", commit(putX), nil, 400, "invalid_request"},
			{"a part for no change", commit(putX), []part{{"x", []byte("1")}, {"y", []byte("2")}}, 400, "invalid_request"},
			{"a part twice", commit(putX), []part{{"x", []byte("1")}, {"x", []byte("2")}}, 400, "invalid_request"},
			{"content inline", commit(map[string]string{"op": "put", "path": "x", "content": "1"}), []part{{"x", []byte("1")}}, 400, "invalid_request"},
			{"a file over the object limit", commit(putX), []part{{"x", random(t, 40<<10)}}, 413, "too_large"},
		} {
			ct, body := multipartBody(t, tc.commit, tc.parts...)
			r := c.doRaw("POST", repoPath("r", "commits"), ct, body, nil)
			if r.status != tc.status || r.code() != tc.code {
				t.Errorf("%s: %d %s, want %d %s", tc.name, r.status, r.body, tc.status, tc.code)
			}
		}

		// The commit part must come first.
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		w, _ := mw.CreateFormFile("x", "x")
		w.Write([]byte("1"))
		mw.WriteField("commit", `{}`)
		mw.Close()
		if r := c.doRaw("POST", repoPath("r", "commits"), mw.FormDataContentType(), buf.Bytes(), nil); r.status != 400 {
			t.Errorf("a file before the commit part: %d %s", r.status, r.body)
		}
		// Nothing was committed by any of them.
		if r := c.do("GET", repoPath("r", "resolve")+"?rev=main", nil, nil); r.status != 404 {
			t.Errorf("after refusals, main: %d %s", r.status, r.body)
		}
	})
}
