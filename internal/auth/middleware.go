package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

type ctxKey struct{}

// FromContext returns the identity a request was authenticated as, if any.
func FromContext(ctx context.Context) (*Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(*Identity)
	return id, ok
}

// WithIdentity returns ctx carrying id.
func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// Middleware requires every request, except to Exempt paths, to carry a
// token the Verifier accepts for an identity the Policy admits.
type Middleware struct {
	Verifier Verifier
	Policy   *Policy
	// Exempt paths are served without credentials (health checks).
	Exempt []string
	Log    *slog.Logger

	refusals refusalLog
}

// refusalsPerMinute bounds the refusals logged one by one each minute.
const refusalsPerMinute = 10

// refusalLog counts refusals logged in the current minute, and those that
// were not.
type refusalLog struct {
	mu      sync.Mutex
	window  time.Time
	logged  int
	dropped int
}

// allow reports whether a refusal at now may be logged one by one, and how
// many were not logged in the minute just ended, to be reported once.
func (l *refusalLog) allow(now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dropped := 0
	if now.Sub(l.window) >= time.Minute {
		dropped = l.dropped
		l.window, l.logged, l.dropped = now, 0, 0
	}
	if l.logged < refusalsPerMinute {
		l.logged++
		return true, dropped
	}
	l.dropped++
	return false, dropped
}

// Wrap returns h behind the middleware.
func (m *Middleware) Wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, p := range m.Exempt {
			if r.URL.Path == p {
				h.ServeHTTP(w, r)
				return
			}
		}
		id, err := m.authenticate(r)
		if err != nil {
			attrs := []any{"method", r.Method, "path", r.URL.Path, "err", err}
			if id != nil {
				attrs = append(attrs, "email", id.Email)
			}
			// No credentials at all is how every Git request starts (Git
			// asks its credential helper on the 401): debug. Anything else
			// is worth an operator's attention, but a flood of refusals
			// must not become a flood of log lines, which cost too: a few
			// a minute one by one, then a count of the rest.
			switch {
			case errors.Is(err, errNoCredentials):
				m.log().Log(r.Context(), slog.LevelDebug, "request refused", attrs...)
			default:
				ok, dropped := m.refusals.allow(time.Now())
				if dropped > 0 {
					m.log().Warn(fmt.Sprintf("%d more requests were refused in the last minute, not logged one by one", dropped))
				}
				if ok {
					m.log().Warn("request refused", attrs...)
				}
			}
			refuse(w, r, err)
			return
		}
		h.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
	})
}

var errNoCredentials = errors.New("no credentials")

// authenticate returns the request's identity, or why it is refused (with
// the identity, when the token was valid but the policy refuses it).
func (m *Middleware) authenticate(r *http.Request) (*Identity, error) {
	tok, ok := Token(r.Header.Get("Authorization"))
	if !ok {
		return nil, &Refusal{Kind: ErrUnauthenticated, Detail: errNoCredentials,
			Reason: "this server needs a Google ID token: as the password (Git, through a credential helper) " +
				"or as Authorization: Bearer (the API); " + freshToken}
	}
	id, err := m.Verifier.Verify(r.Context(), tok)
	if err != nil {
		return nil, err
	}
	if !m.Policy.Allows(id) {
		return id, &Refusal{Kind: ErrForbidden,
			Reason: id.Email + " is not allowed on this server; ask its operator to admit the account or its domain"}
	}
	return id, nil
}

func (m *Middleware) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

// refuse answers 401 (with a challenge, so Git asks its credential helper)
// or 403, as JSON for the API and plain text for Git.
func refuse(w http.ResponseWriter, r *http.Request, err error) {
	msg := "the credential was refused"
	var rf *Refusal
	if errors.As(err, &rf) {
		msg = rf.Reason
	}
	status, code := http.StatusUnauthorized, "unauthenticated"
	if errors.Is(err, ErrForbidden) {
		status, code = http.StatusForbidden, "forbidden"
	} else {
		w.Header().Add("WWW-Authenticate", `Basic realm="Hetchy", charset="UTF-8"`)
		bearer := `Bearer realm="Hetchy"`
		if !errors.Is(err, errNoCredentials) {
			// RFC 6750: a token was sent and refused.
			bearer += `, error="invalid_token", error_description=` + quote(msg)
		}
		w.Header().Add("WWW-Authenticate", bearer)
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
		return
	}
	http.Error(w, "hetchy: "+msg, status)
}

// quote makes a header quoted-string of s.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
