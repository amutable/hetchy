package config_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/auth/authtest"
	"github.com/amutable/hetchy/internal/config"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/testenv"
)

func TestAuthRequired(t *testing.T) {
	for env, ok := range map[string]bool{"": false, "nonsense": false, "none": true, "google": false} {
		t.Setenv("HETCHY_AUTH", env)
		t.Setenv("HETCHY_AUTH_AUDIENCES", "")
		_, err := config.Handler(t.Context(), memstore.New(), slog.Default())
		if (err == nil) != ok {
			t.Errorf("HETCHY_AUTH=%q: err %v", env, err)
		}
	}
}

// helper is the credential helper of docs/DEPLOY.md, with a fixed token in
// place of `gcloud auth print-identity-token`.
func helper(tok string) string {
	return `credential.helper=!f() { test "$1" = get || exit 0; echo username=oauth2; echo "password=` + tok + `"; }; f`
}

func TestGoogleAuthEndToEnd(t *testing.T) {
	iss := authtest.NewIssuer(t)
	t.Setenv("HETCHY_AUTH", "google")
	t.Setenv("HETCHY_AUTH_AUDIENCES", auth.GcloudClientID+",https://hetchy.example.run.app")
	t.Setenv("HETCHY_AUTH_DOMAINS", "example.com")
	t.Setenv("HETCHY_AUTH_EMAILS", "gc@proj.iam.gserviceaccount.com")
	h, err := config.Handler(t.Context(), memstore.New(), slog.Default(), iss.Option())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	remote := srv.URL + "/team/r.git"

	ada := iss.Token(t, authtest.Claims{"aud": auth.GcloudClientID, "email": "ada@example.com", "hd": "example.com"})
	eve := iss.Token(t, authtest.Claims{"aud": auth.GcloudClientID, "email": "eve@evil.com", "hd": "evil.com"})
	gc := iss.Token(t, authtest.Claims{"aud": "https://hetchy.example.run.app", "email": "gc@proj.iam.gserviceaccount.com"})

	src := testenv.GitRepo(t)
	head := testenv.Commit(t, src, "one", map[string]string{"f": "1"})

	// Each refusal, and what Git shows the user.
	expired := iss.Token(t, authtest.Claims{"aud": auth.GcloudClientID, "email": "ada@example.com", "hd": "example.com",
		"iat": time.Now().Add(-2 * time.Hour).Unix(), "exp": time.Now().Add(-time.Hour).Unix()})
	otherAud := iss.Token(t, authtest.Claims{"aud": "https://elsewhere.example", "email": "ada@example.com", "hd": "example.com"})
	for _, c := range []struct {
		name string
		args []string
		says string
	}{
		// With no credentials Git does not show the body: it asks for a
		// username (here, with prompts off, it says it could not).
		{"no credentials", nil, "could not read Username"},
		{"outside the domain", []string{"-c", helper(eve)}, "remote: hetchy: eve@evil.com is not allowed on this server; ask its operator to admit the account or its domain"},
		{"expired token", []string{"-c", helper(expired)}, "remote: hetchy: the token has expired; get a fresh one with: gcloud auth print-identity-token"},
		{"another audience", []string{"-c", helper(otherAud)}, `remote: hetchy: the token is for audience "https://elsewhere.example", which this server does not accept`},
	} {
		out, err := testenv.TryGit(t, src, append(c.args, "push", remote, "main")...)
		if err == nil {
			t.Fatalf("%s: push succeeded:\n%s", c.name, out)
		}
		t.Logf("%s: git says:\n%s", c.name, out)
		if !strings.Contains(out, c.says) {
			t.Errorf("%s: git did not show %q:\n%s", c.name, c.says, out)
		}
	}
	// A domain user, through a credential helper as DEPLOY.md configures.
	testenv.Git(t, src, "-c", helper(ada), "push", "-q", remote, "main")
	dst := filepath.Join(t.TempDir(), "c")
	testenv.Git(t, "", "-c", helper(ada), "clone", "-q", remote, dst)
	if got := testenv.Git(t, dst, "rev-parse", "HEAD"); got != head {
		t.Fatalf("cloned %s, pushed %s", got, head)
	}

	// The API, with a Bearer token; a service account allowed by email.
	call := func(method, path, tok string) int {
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, tc := range []struct {
		method, path, tok string
		want              int
	}{
		{"GET", "/api/v1/repos/team%2Fr/resolve?rev=main", ada, 200},
		{"GET", "/api/v1/repos/team%2Fr/resolve?rev=main", "", 401},
		{"GET", "/api/v1/repos/team%2Fr/resolve?rev=main", eve, 403},
		{"POST", "/api/v1/gc", gc, 200},
		{"GET", "/health", "", 200},
	} {
		if got := call(tc.method, tc.path, tc.tok); got != tc.want {
			t.Errorf("%s %s (%s): %d, want %d", tc.method, tc.path, strings.SplitN(tc.tok, ".", 2)[0], got, tc.want)
		}
	}
}
