package gcsstore

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

// Endpoint returns the client options for a GCS-compatible service other
// than Google's, whose JSON API is at the base URL endpoint (e.g.
// https://storage.internal:9100). Requests carry a bearer token: read from
// tokenFile, and read again whenever the file changes, so that whatever
// renews it (a cron job, or the kubelet for a projected service account
// token) need not restart Hetchy; or else token itself; or none.
//
// The token goes in an HTTP client of Hetchy's own, which the storage
// client uses as it is: the client's own authentication is Google's, and
// $STORAGE_EMULATOR_HOST would turn it off. Reads go through the JSON API,
// as a compatible service need not serve the XML API the client reads
// through by default.
func Endpoint(endpoint, token, tokenFile string) []option.ClientOption {
	var t tokenSource = staticToken(token)
	if tokenFile != "" {
		t = &fileToken{path: tokenFile}
	}
	return []option.ClientOption{
		option.WithEndpoint(strings.TrimSuffix(endpoint, "/") + "/storage/v1/"),
		option.WithHTTPClient(&http.Client{Transport: &bearer{token: t}}),
		storage.WithJSONReads(),
	}
}

type tokenSource interface {
	token() (string, error)
}

type staticToken string

func (s staticToken) token() (string, error) { return string(s), nil }

// fileToken reads a token from a file, again whenever its modification
// time or size changes.
type fileToken struct {
	path string

	mu      sync.Mutex
	mod     time.Time
	size    int64
	current string
}

func (f *fileToken) token() (string, error) {
	fi, err := os.Stat(f.path)
	if err != nil {
		return "", fmt.Errorf("gcsstore: token file: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.current != "" && fi.ModTime().Equal(f.mod) && fi.Size() == f.size {
		return f.current, nil
	}
	b, err := os.ReadFile(f.path)
	if err != nil {
		return "", fmt.Errorf("gcsstore: token file: %w", err)
	}
	t := string(bytes.TrimSpace(b))
	if t == "" {
		return "", fmt.Errorf("gcsstore: token file %s is empty", f.path)
	}
	f.current, f.mod, f.size = t, fi.ModTime(), fi.Size()
	return t, nil
}

// bearer adds the token, if there is one, to each request.
type bearer struct {
	token tokenSource
}

func (b *bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	t, err := b.token.token()
	if err != nil {
		if r.Body != nil {
			r.Body.Close() // as RoundTrip must, even on error
		}
		return nil, err
	}
	if t != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+t)
	}
	return http.DefaultTransport.RoundTrip(r)
}
