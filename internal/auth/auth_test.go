package auth_test

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/auth/authtest"
)

const aud = auth.GcloudClientID

func TestVerify(t *testing.T) {
	iss := authtest.NewIssuer(t)
	other := authtest.NewIssuer(t)
	v := iss.Verifier(t, aud, "https://hetchy.example.run.app")
	user := authtest.Claims{"aud": aud, "email": "Ada@Example.com", "hd": "example.com"}

	id, err := v.Verify(t.Context(), iss.Token(t, user))
	if err != nil {
		t.Fatal(err)
	}
	if id.Email != "ada@example.com" || id.Domain != "example.com" {
		t.Fatalf("identity %+v", id)
	}
	sa := authtest.Claims{"aud": "https://hetchy.example.run.app", "email": "gc@p.iam.gserviceaccount.com", "hd": nil}
	if _, err := v.Verify(t.Context(), iss.Token(t, sa)); err != nil {
		t.Fatalf("service account token: %v", err)
	}

	with := func(k string, val any) authtest.Claims {
		c := authtest.Claims{}
		for kk, vv := range user {
			c[kk] = vv
		}
		c[k] = val
		return c
	}
	now := time.Now()
	for name, tok := range map[string]string{
		"wrong audience":       iss.Token(t, with("aud", "someone-else.apps.googleusercontent.com")),
		"wrong issuer":         iss.Token(t, with("iss", "https://evil.example.com")),
		"expired":              iss.Token(t, with("exp", now.Add(-time.Minute).Unix())),
		"issued in the future": iss.Token(t, with("iat", now.Add(time.Hour).Unix())),
		"unverified email":     iss.Token(t, with("email_verified", false)),
		"no email":             iss.Token(t, with("email", nil)),
		"forged signature":     other.Token(t, user),
		"IAP assertion":        iss.IAPToken(t, user),
		"garbage":              "not.a.jwt",
		"tampered payload":     tamper(iss.Token(t, user)),
	} {
		if _, err := v.Verify(t.Context(), tok); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: Verify = %v, want ErrUnauthenticated", name, err)
		}
	}
}

// tamper swaps the payload for one claiming another email, keeping the
// signature.
func tamper(tok string) string {
	parts := strings.Split(tok, ".")
	p := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://accounts.google.com","aud":"` + aud +
		`","email":"mallory@example.com","email_verified":true,"hd":"example.com","exp":9999999999,"iat":1}`))
	return parts[0] + "." + p + "." + parts[2]
}

func TestPolicy(t *testing.T) {
	p := &auth.Policy{Domains: []string{"example.com"}, Emails: []string{"gc@p.iam.gserviceaccount.com", "contractor@gmail.com"}}
	for _, tc := range []struct {
		id   auth.Identity
		want bool
	}{
		{auth.Identity{Email: "ada@example.com", Domain: "example.com"}, true},
		{auth.Identity{Email: "ada@example.com"}, false}, // a consumer account with a company address
		{auth.Identity{Email: "eve@evil.com", Domain: "evil.com"}, false},
		{auth.Identity{Email: "gc@p.iam.gserviceaccount.com"}, true},
		{auth.Identity{Email: "Contractor@Gmail.com"}, true},
	} {
		if got := p.Allows(&tc.id); got != tc.want {
			t.Errorf("Allows(%+v) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestToken(t *testing.T) {
	basic := func(s string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(s)) }
	for h, want := range map[string]string{
		"Bearer abc":           "abc",
		"bearer abc":           "abc",
		basic("oauth2:tok.en"): "tok.en",
		basic("anyone:x:y"):    "x:y",
		basic("nopassword:"):   "",
		basic("nocolon"):       "",
		"Basic !!!":            "",
		"Digest abc":           "",
		"":                     "",
	} {
		got, ok := auth.Token(h)
		if got != want || ok != (want != "") {
			t.Errorf("Token(%q) = %q, %v; want %q", h, got, ok, want)
		}
	}
}

func TestMiddleware(t *testing.T) {
	iss := authtest.NewIssuer(t)
	m := &auth.Middleware{
		Verifier: iss.Verifier(t, aud),
		Policy:   &auth.Policy{Domains: []string{"example.com"}},
		Exempt:   []string{"/health"},
	}
	var seen string
	srv := httptest.NewServer(m.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := auth.FromContext(r.Context()); ok {
			seen = id.Email
		}
	})))
	defer srv.Close()
	do := func(path, authz string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if r := do("/health", ""); r.StatusCode != 200 {
		t.Errorf("health: %d", r.StatusCode)
	}
	r := do("/r.git/info/refs", "")
	if r.StatusCode != 401 || !strings.Contains(strings.Join(r.Header.Values("WWW-Authenticate"), ","), "Basic") {
		t.Errorf("no credentials: %d %v", r.StatusCode, r.Header)
	}
	good := iss.Token(t, authtest.Claims{"aud": aud, "email": "ada@example.com", "hd": "example.com"})
	if r := do("/x", "Bearer "+good); r.StatusCode != 200 || seen != "ada@example.com" {
		t.Errorf("valid token: %d, identity %q", r.StatusCode, seen)
	}
	outsider := iss.Token(t, authtest.Claims{"aud": aud, "email": "eve@evil.com", "hd": "evil.com"})
	if r := do("/api/v1/gc", "Bearer "+outsider); r.StatusCode != 403 || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("outsider: %d %s", r.StatusCode, r.Header.Get("Content-Type"))
	}
}

func FuzzToken(f *testing.F) {
	f.Add("Bearer abc")
	f.Add("Basic b2F1dGgyOnRvaw==")
	f.Fuzz(func(t *testing.T, h string) {
		tok, ok := auth.Token(h)
		if ok && tok == "" {
			t.Fatal("ok with an empty token")
		}
	})
}
