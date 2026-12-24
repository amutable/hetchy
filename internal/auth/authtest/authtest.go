// Package authtest mints Google-style ID tokens for tests, signed with keys
// that it also serves in place of Google's, so the real verifier runs.
package authtest

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"testing"
	"time"

	"google.golang.org/api/option"

	"github.com/amutable/hetchy/internal/auth"
)

// Issuer signs tokens and serves its public keys at Google's key URLs.
type Issuer struct {
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey
}

// NewIssuer makes an issuer with fresh keys.
func NewIssuer(t testing.TB) *Issuer {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Issuer{rsaKey: rk, ecKey: ek}
}

// Option makes a verifier fetch keys from this issuer instead of Google.
func (i *Issuer) Option() option.ClientOption {
	return option.WithHTTPClient(&http.Client{Transport: i})
}

// Verifier returns the real Google verifier, trusting this issuer's keys.
func (i *Issuer) Verifier(t testing.TB, audiences ...string) *auth.Google {
	g, err := auth.NewGoogle(t.Context(), audiences, i.Option())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// RoundTrip serves the RS256 key set for any URL except IAP's, which gets
// the ES256 set.
func (i *Issuer) RoundTrip(r *http.Request) (*http.Response, error) {
	var keys []map[string]string
	if r.URL.Host == "www.gstatic.com" {
		keys = []map[string]string{{
			"kty": "EC", "alg": "ES256", "crv": "P-256", "kid": "ec1", "use": "sig",
			"x": b64(i.ecKey.X.FillBytes(make([]byte, 32))), "y": b64(i.ecKey.Y.FillBytes(make([]byte, 32))),
		}}
	} else {
		keys = []map[string]string{{
			"kty": "RSA", "alg": "RS256", "kid": "rsa1", "use": "sig",
			"n": b64(i.rsaKey.N.Bytes()), "e": b64(big.NewInt(int64(i.rsaKey.E)).Bytes()),
		}}
	}
	body, _ := json.Marshal(map[string]any{"keys": keys})
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"max-age=3600"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    r,
	}, nil
}

// Claims for a token; Token fills in sensible defaults for unset fields.
type Claims map[string]any

// Token signs claims with RS256 (Google's ID tokens). Defaults: issuer
// https://accounts.google.com, issued now, expiring in an hour, verified
// email.
func (i *Issuer) Token(t testing.TB, c Claims) string {
	now := time.Now()
	full := Claims{
		"iss": "https://accounts.google.com", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		"sub": "1234567890", "email_verified": true,
	}
	for k, v := range c {
		if v == nil {
			delete(full, k)
		} else {
			full[k] = v
		}
	}
	return i.sign(t, full, "RS256", "rsa1")
}

// IAPToken signs claims with ES256 and IAP's issuer, as IAP's assertion
// headers are.
func (i *Issuer) IAPToken(t testing.TB, c Claims) string {
	now := time.Now()
	full := Claims{"iss": "https://cloud.google.com/iap", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "email_verified": true}
	for k, v := range c {
		full[k] = v
	}
	return i.sign(t, full, "ES256", "ec1")
}

func (i *Issuer) sign(t testing.TB, c Claims, alg, kid string) string {
	h, _ := json.Marshal(map[string]string{"alg": alg, "kid": kid, "typ": "JWT"})
	p, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	signing := b64(h) + "." + b64(p)
	sum := sha256.Sum256([]byte(signing))
	var sig []byte
	switch alg {
	case "RS256":
		sig, err = rsa.SignPKCS1v15(rand.Reader, i.rsaKey, crypto.SHA256, sum[:])
	case "ES256":
		var r, s *big.Int
		r, s, err = ecdsa.Sign(rand.Reader, i.ecKey, sum[:])
		if err == nil {
			sig = append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + b64(sig)
}
