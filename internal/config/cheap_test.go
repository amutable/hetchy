package config

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/option"

	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/auth/authtest"
	"github.com/amutable/hetchy/internal/githttp"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/memstore"
)

// countingTransport counts fetches of the signing keys.
type countingTransport struct {
	rt http.RoundTripper
	n  *atomic.Int64
}

func (c countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.rt.RoundTrip(r)
}

// countingBody counts the request body read.
type countingBody struct {
	r io.Reader
	n *atomic.Int64
}

func (c countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (c countingBody) Close() error { return nil }

// Refusing an unauthenticated request costs next to nothing: no store
// operation, no byte of its body read, no check of a signature on a token
// that is malformed or expired (the keys are never even fetched), and, in
// a flood of them, a bounded number of log lines.
func TestRefusalsAreCheap(t *testing.T) {
	const aud = "https://hetchy.example.run.app"
	iss := authtest.NewIssuer(t)
	var keyFetches, bodyRead atomic.Int64
	v, err := auth.NewGoogle(t.Context(), []string{aud},
		option.WithHTTPClient(&http.Client{Transport: countingTransport{iss, &keyFetches}}))
	if err != nil {
		t.Fatal(err)
	}
	s := &store.Metered{Store: memstore.New()}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m := &auth.Middleware{Verifier: v, Policy: &auth.Policy{Domains: []string{"example.com"}}, Log: log}
	h := m.Wrap(&githttp.Handler{Repos: &repo.Repos{Store: s}, Log: log})

	expired := iss.Token(t, authtest.Claims{"aud": aud, "email": "ada@example.com", "hd": "example.com",
		"iat": time.Now().Add(-2 * time.Hour).Unix(), "exp": time.Now().Add(-time.Hour).Unix()})
	for name, authz := range map[string]string{
		"no credentials":  "",
		"malformed token": "Bearer not-a-token",
		"basic, garbage":  "Basic " + "eDp5", // x:y
		"expired token":   "Bearer " + expired,
	} {
		for range 100 {
			r := httptest.NewRequest(http.MethodPost, "/r.git/git-upload-pack", nil)
			r.Body = countingBody{strings.NewReader(strings.Repeat("0032want 0000000000000000000000000000000000000000\n", 1000)), &bodyRead}
			if authz != "" {
				r.Header.Set("Authorization", authz)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s: %d, want 401", name, w.Code)
			}
		}
	}
	tot := &s.Total
	if n := tot.Reads.Load() + tot.Writes.Load() + tot.Lists.Load() + tot.Deletes.Load(); n != 0 {
		t.Errorf("refusals made %d store operations", n)
	}
	if n := bodyRead.Load(); n != 0 {
		t.Errorf("refusals read %d bytes of request bodies", n)
	}
	if n := keyFetches.Load(); n != 0 {
		t.Errorf("refusals fetched the signing keys %d times: a signature was checked", n)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n > 10 {
		t.Errorf("300 refused credentials logged %d warnings, want at most 10 a minute:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "level=INFO") {
		t.Errorf("a refusal for no credentials, which starts every Git request, was logged above debug:\n%s", logs.String())
	}
}
