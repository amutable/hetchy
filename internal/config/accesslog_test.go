package config

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// Each answered request is one log line with its outcome, its caller, and
// what it cost: bytes each way, and its store operations and bytes.
func TestAccessLog(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := &store.Metered{Store: memstore.New()}
	h := accessLog(log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			http.Error(w, "no", http.StatusServiceUnavailable)
			return
		}
		io.ReadAll(r.Body)
		s.Put(r.Context(), "k", strings.NewReader("abc"), store.Condition{})
		if rc, _, err := s.Get(r.Context(), "k"); err == nil {
			io.ReadAll(rc)
			rc.Close()
		}
		w.Write([]byte("hello"))
		w.(http.Flusher).Flush() // side-band streaming needs it
	}))
	for _, p := range []string{"/r.git/info/refs", "/fail", "/health"} {
		r := httptest.NewRequest("POST", p, strings.NewReader("ping"))
		r = r.WithContext(auth.WithIdentity(r.Context(), &auth.Identity{Email: "ada@example.com"}))
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d log lines:\n%s", len(lines), buf.String())
	}
	for i, want := range []struct {
		level, path string
		status      float64
	}{{"INFO", "/r.git/info/refs", 200}, {"WARN", "/fail", 503}, {"DEBUG", "/health", 200}} {
		var e map[string]any
		json.Unmarshal([]byte(lines[i]), &e)
		if e["level"] != want.level || e["path"] != want.path || e["status"] != want.status ||
			e["email"] != "ada@example.com" || e["duration_ms"] == nil || e["msg"] != "request" {
			t.Errorf("line %d: %s", i, lines[i])
		}
	}
	var first map[string]any
	json.Unmarshal([]byte(lines[0]), &first)
	for k, want := range map[string]float64{
		"bytes_in": 4, "bytes_out": 5, "store_reads": 1, "store_writes": 1,
		"store_lists": 0, "store_deletes": 0, "store_bytes_read": 3, "store_bytes_written": 3,
	} {
		if first[k] != want {
			t.Errorf("%s: %v, want %v", k, first[k], want)
		}
	}
}
