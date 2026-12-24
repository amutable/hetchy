// Package auth authenticates requests with Google-issued OIDC ID tokens and
// authorizes them by Google Workspace domain or email address.
//
// A token arrives as `Authorization: Bearer <token>` (API clients) or as the
// password of HTTP Basic auth (Git, through a credential helper; the user
// name is ignored). See docs/DEPLOY.md for the client setup.
package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/api/idtoken"
	"google.golang.org/api/option"
)

// Identity is an authenticated caller.
type Identity struct {
	Email string
	// Domain is the Google Workspace domain of the account (the hd claim);
	// empty for consumer accounts and service accounts.
	Domain  string
	Subject string
}

// ErrUnauthenticated is returned for a missing, malformed, forged, or
// expired credential.
var ErrUnauthenticated = errors.New("unauthenticated")

// ErrForbidden is returned for a valid identity the policy does not admit.
var ErrForbidden = errors.New("forbidden")

// Refusal is a refused credential: its kind (ErrUnauthenticated or
// ErrForbidden), why in words for the person who sent it, and any detail
// for the operator's log only.
type Refusal struct {
	Kind   error
	Reason string
	Detail error
}

func (r *Refusal) Error() string {
	s := r.Kind.Error() + ": " + r.Reason
	if r.Detail != nil {
		s += " (" + r.Detail.Error() + ")"
	}
	return s
}

func (r *Refusal) Unwrap() []error {
	if r.Detail == nil {
		return []error{r.Kind}
	}
	return []error{r.Kind, r.Detail}
}

func unauthenticated(reason string, detail error) error {
	return &Refusal{Kind: ErrUnauthenticated, Reason: reason, Detail: detail}
}

// freshToken says how to get a token that will be accepted.
const freshToken = "get a fresh one with: gcloud auth print-identity-token"

// Verifier turns a token into an identity.
type Verifier interface {
	Verify(ctx context.Context, token string) (*Identity, error)
}

// Issuers are the issuers of Google's OIDC ID tokens.
var Issuers = []string{"accounts.google.com", "https://accounts.google.com"}

// GcloudClientID is the OAuth client of the gcloud CLI: the audience of the
// ID tokens `gcloud auth print-identity-token` prints for a user account.
const GcloudClientID = "32555940559.apps.googleusercontent.com"

// maxSkew is the clock skew allowed on a token's issue time.
const maxSkew = 5 * time.Minute

// Google verifies Google-issued ID tokens: the signature (Google's published
// keys, cached), the issuer, expiry, issue time, audience, and a verified
// email address.
type Google struct {
	// Audiences are the aud values accepted: GcloudClientID for users'
	// gcloud tokens, the service URL for service accounts' tokens.
	Audiences []string
	validator *idtoken.Validator
	now       func() time.Time
}

// NewGoogle returns a verifier accepting the given audiences. opts configure
// the HTTP client that fetches Google's keys (tests substitute their own).
func NewGoogle(ctx context.Context, audiences []string, opts ...option.ClientOption) (*Google, error) {
	if len(audiences) == 0 {
		return nil, errors.New("auth: no audiences configured")
	}
	opts = append([]option.ClientOption{option.WithoutAuthentication()}, opts...)
	v, err := idtoken.NewValidator(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &Google{Audiences: audiences, validator: v, now: time.Now}, nil
}

// Verify checks a token. The idtoken package checks the signature against
// Google's keys and the expiry; it does not check the issuer, and it also
// accepts tokens signed with IAP's keys, so those checks are made here.
func (g *Google) Verify(ctx context.Context, token string) (*Identity, error) {
	p, err := g.validator.Validate(ctx, token, "")
	if err != nil {
		if strings.Contains(err.Error(), "expired") {
			return nil, unauthenticated("the token has expired; "+freshToken, err)
		}
		return nil, unauthenticated("the credential is not a valid Google ID token; "+freshToken, err)
	}
	if !slices.Contains(Issuers, p.Issuer) {
		return nil, unauthenticated(fmt.Sprintf("the token was issued by %q, not by Google", p.Issuer), nil)
	}
	if !slices.Contains(g.Audiences, p.Audience) {
		return nil, unauthenticated(fmt.Sprintf("the token is for audience %q, which this server does not accept (it accepts %s); %s",
			p.Audience, strings.Join(g.Audiences, ", "), freshToken), nil)
	}
	now := g.now()
	if time.Unix(p.IssuedAt, 0).After(now.Add(maxSkew)) {
		return nil, unauthenticated("the token's issue time is in the future; check this machine's clock", nil)
	}
	if now.After(time.Unix(p.Expires, 0)) {
		return nil, unauthenticated("the token has expired; "+freshToken, nil)
	}
	email, _ := p.Claims["email"].(string)
	verified, _ := p.Claims["email_verified"].(bool)
	if email == "" || !verified {
		return nil, unauthenticated("the token carries no verified email address; request it with the email scope ("+
			"gcloud auth print-identity-token includes it)", nil)
	}
	hd, _ := p.Claims["hd"].(string)
	return &Identity{Email: strings.ToLower(email), Domain: strings.ToLower(hd), Subject: p.Subject}, nil
}

// Policy admits identities by Workspace domain or by exact email address.
type Policy struct {
	// Domains admits every account of these Google Workspace domains, by
	// the token's hd claim. (An email address's suffix is not enough: an
	// unmanaged consumer account can carry a company address.)
	Domains []string
	// Emails admits these accounts, including service accounts.
	Emails []string
}

// Allows reports whether the policy admits id.
func (p *Policy) Allows(id *Identity) bool {
	if id.Domain != "" && slices.ContainsFunc(p.Domains, func(d string) bool { return strings.EqualFold(d, id.Domain) }) {
		return true
	}
	return slices.ContainsFunc(p.Emails, func(e string) bool { return strings.EqualFold(e, id.Email) })
}

// Token extracts the credential from an Authorization header: a Bearer
// token, or the password of Basic auth.
func Token(header string) (string, bool) {
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	switch {
	case strings.EqualFold(scheme, "Bearer"):
		return rest, rest != ""
	case strings.EqualFold(scheme, "Basic"):
		raw, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return "", false
		}
		_, pass, ok := strings.Cut(string(raw), ":")
		return pass, ok && pass != ""
	}
	return "", false
}
