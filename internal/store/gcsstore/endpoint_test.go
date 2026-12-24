package gcsstore_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/store/gcsstore"
)

// A token file is read again when it changes, so a renewed token is used
// without restarting; requests go to the endpoint's JSON API.
func TestEndpointTokenFile(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "") // as in production
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if r.URL.Query().Get("alt") == "media" {
			io.WriteString(w, "hi")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"name":"k","bucket":"b","generation":"7","size":"2"}`)
	}))
	defer srv.Close()

	file := filepath.Join(t.TempDir(), "token")
	write := func(s string, mod time.Time) {
		if err := os.WriteFile(file, []byte(s+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	write("first", time.Unix(1000, 0))

	s, err := gcsstore.New(t.Context(), "b", gcsstore.Endpoint(srv.URL, "", file)...)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Stat(t.Context(), "k"); err != nil {
		t.Fatal(err)
	}
	write("second", time.Unix(2000, 0))
	rc, err := s.GetRange(t.Context(), "k", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()

	mu.Lock()
	defer mu.Unlock()
	want := []string{"/storage/v1/b/b/o/k Bearer first", "/storage/v1/b/b/o/k Bearer second"}
	if len(seen) != 2 || seen[0] != want[0] || seen[1] != want[1] {
		t.Fatalf("requests %q, want %q", seen, want)
	}
}
