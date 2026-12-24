package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/repo"
)

// What a caller reads for each failure the API maps: the status, the code,
// and words that say what happened and what to do, with no internals.
func TestFailMessages(t *testing.T) {
	h := &Handler{}
	for _, c := range []struct {
		err    error
		status int
		code   string
		says   string
	}{
		{manifest.ErrContention, 503, "unavailable", "the repository is busy with other writes, and this one was not made; retry it (with the same idempotency key)"},
		{manifest.ErrTooSlow, 503, "unavailable", "the write took too long, and was not made; retry it (with the same idempotency key)"},
		{fmt.Errorf("pack p: %w", &manifest.NewerFormatError{Repo: "team/r", Pack: "p", Format: 3, Known: 2}), 503, "unavailable",
			`repository "team/r" was written by a newer version of Hetchy than this server; the server must be updated`},
		{repo.ErrNotFound, 404, "not_found", `repository "team/r" does not exist; a commit to it creates it`},
		{repo.ErrInvalidName, 400, "invalid_request", `"team/r" is not a valid repository name`},
		{fmt.Errorf("reading the manifest: %w", errors.New("googleapi: Error 503")), 500, "internal",
			"the server failed; nothing was changed by this request, so it can be retried (the server's log has the detail)"},
	} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/v1/repos/team%2Fr/resolve", nil)
		h.fail(&request{ResponseWriter: rec, r: r, repo: "team/r"}, c.err)
		var body struct {
			Error struct{ Code, Message string }
		}
		json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.status || body.Error.Code != c.code || !strings.Contains(body.Error.Message, c.says) {
			t.Errorf("%v: %d %s %q, want %d %s %q", c.err, rec.Code, body.Error.Code, body.Error.Message, c.status, c.code, c.says)
		}
		for _, leak := range []string{"manifest:", "googleapi", "repository not found", "storage format"} {
			if strings.Contains(body.Error.Message, leak) {
				t.Errorf("%v: message leaks %q: %s", c.err, leak, body.Error.Message)
			}
		}
	}
}

// An invalid repository name is a bad request, explained, as it is to Git.
func TestInvalidNameMessage(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Handler{}).ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/repos/..%2Fx/resolve", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `\"../x\" is not a valid repository name`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
