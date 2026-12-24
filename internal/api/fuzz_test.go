package api

import (
	"encoding/json"
	"testing"
)

func FuzzCommitRequest(f *testing.F) {
	f.Add(`{"branch":"main","message":"m","author":{"name":"a","email":"e"},"changes":[{"op":"put","path":"x","content":"aGk=","encoding":"base64","mode":"100755"}]}`, "")
	f.Add(`{"branch":"main","expectedHead":null,"message":"m","author":{"name":"a","email":"e"},"changes":[{"op":"delete","path":"x"}]}`, "k")
	f.Add(`{"expectedHead":"zz"}`, "")
	f.Add(`{"branch":"main","message":"m","author":{"name":"a","email":"e"},"changes":[{"op":"put","path":"x"}]}`, "")
	f.Fuzz(func(t *testing.T, body, key string) {
		var in commitRequest
		if json.Unmarshal([]byte(body), &in) != nil {
			return
		}
		// As a JSON commit, and as the commit part of a multipart one.
		for _, parts := range []bool{false, true} {
			check(t, &in, key, parts)
		}
	})
}

func check(t *testing.T, in *commitRequest, key string, parts bool) {
	req, err := toCommitRequest(in, key, parts)
	if err != nil {
		return
	}
	if len(req.Changes) != len(in.Changes) {
		t.Fatalf("%d changes became %d", len(in.Changes), len(req.Changes))
	}
	if req.Expect != nil && len(in.ExpectedHead) == 0 {
		t.Fatal("an absent expectedHead became a condition")
	}
	for i, c := range in.Changes {
		if parts && c.Op == "put" && c.Content != nil {
			t.Fatalf("changes[%d]: a multipart put with inline content was taken", i)
		}
	}
}
