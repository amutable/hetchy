package config

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/githttp"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

// A push's access-log line counts every store write the push made: its
// chunks, index, entry list, descriptor and manifest.
func TestPushCostLogged(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	s := &store.Metered{Store: memstore.New()}
	srv := httptest.NewServer(accessLog(log, &githttp.Handler{Repos: &repo.Repos{Store: s, ChunkSize: 4096}, Log: log}))
	t.Cleanup(srv.Close)

	src := testenv.GitRepo(t)
	testenv.Commit(t, src, "one", map[string]string{"a": strings.Repeat("some content\n", 2000)})
	testenv.Git(t, src, "push", "-q", srv.URL+"/r.git", "main")

	var line map[string]any
	for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var e map[string]any
		if json.Unmarshal([]byte(l), &e) == nil && e["msg"] == "request" && strings.HasSuffix(e["path"].(string), "git-receive-pack") {
			line = e
		}
	}
	if line == nil {
		t.Fatalf("no access-log line for the push:\n%s", logs.String())
	}
	if got, want := line["store_writes"], float64(s.Total.Writes.Load()); got != want {
		t.Errorf("push logged %v store writes; the store saw %v", got, want)
	}
	if got := line["store_writes"].(float64); got < 5 {
		t.Errorf("push logged %v store writes, want at least 5 (chunks, index, entry list, descriptor, manifest)", got)
	}
}
