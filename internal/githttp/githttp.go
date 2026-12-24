// Package githttp serves Git's smart HTTP protocol from repositories in a
// store: upload-pack (clone, fetch; protocol v2, with v0 for older clients)
// and receive-pack (push).
package githttp

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/pktline"
	"github.com/amutable/hetchy/internal/repo"
)

// Agent is the agent string Hetchy advertises.
const Agent = "hetchy/0"

// MaxRequestBody bounds a request body (a pushed pack, after gzip).
const MaxRequestBody = 2 << 30

// Handler serves repositories at /<name>.git/... (".git" is optional).
type Handler struct {
	Repos *repo.Repos
	// NonFastForward is what becomes of a push that moves a branch to a
	// commit not descended from its current one: accepted with a warning
	// (the zero value), refused until confirmed by pushing it again, or
	// refused.
	NonFastForward repo.NonFastForwardPolicy
	Log            *slog.Logger
}

func (h *Handler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

// ServeHTTP routes a smart HTTP request.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	var name, action string
	for _, a := range []string{"/info/refs", "/git-upload-pack", "/git-receive-pack"} {
		if n, ok := strings.CutSuffix(path, a); ok {
			name, action = n, a[1:]
			break
		}
	}
	name = strings.TrimSuffix(name, ".git")
	switch {
	case action == "":
		notFound(w, "not a Git URL: repositories are served at /<name>.git")
		return
	case !repo.ValidName(name):
		notFound(w, invalidName(name))
		return
	}
	switch {
	case action == "info/refs" && r.Method == http.MethodGet:
		h.infoRefs(w, r, name)
	case action == "git-upload-pack" && r.Method == http.MethodPost:
		// Memory is reserved before the repository is opened or the
		// request read.
		release, err := h.Repos.Admit(r.Context(), repo.Fetch)
		if err != nil {
			h.refuse(w, r, name, action, err)
			return
		}
		defer release()
		h.uploadPack(w, r, name)
	case action == "git-receive-pack" && r.Method == http.MethodPost:
		release, err := h.Repos.Admit(r.Context(), repo.Push)
		if err != nil {
			h.refuse(w, r, name, action, err)
			return
		}
		defer release()
		h.receivePack(w, r, name)
	default:
		w.Header().Set("Allow", map[bool]string{true: "GET", false: "POST"}[action == "info/refs"])
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func protocolV2(r *http.Request) bool {
	for _, p := range strings.Split(r.Header.Get("Git-Protocol"), ":") {
		if p == "version=2" {
			return true
		}
	}
	return false
}

func (h *Handler) infoRefs(w http.ResponseWriter, r *http.Request, name string) {
	service := r.URL.Query().Get("service")
	if service != "git-upload-pack" && service != "git-receive-pack" {
		http.Error(w, "only smart HTTP is supported; use a Git client", http.StatusForbidden)
		return
	}
	snap, err := h.Repos.Open(r.Context(), name)
	if err != nil {
		h.fail(w, name, err)
		return
	}
	defer snap.Close()
	if service == "git-upload-pack" && !snap.Exists() {
		notFound(w, missing(name))
		return
	}
	noCache(w)
	w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
	pw := pktline.NewWriter(w)
	pw.Line("# service=%s", service)
	pw.Flush()
	// The repository's object format; for one not created yet, the format
	// a push will create it in. Git refuses, before sending anything, a
	// push of a repository in the other format.
	if service == "git-upload-pack" && protocolV2(r) {
		advertiseV2(pw, snap.Format)
	} else {
		caps := uploadPackCapsV0 + " object-format=" + snap.Format.String()
		if service == "git-receive-pack" {
			caps = receivePackCaps + " object-format=" + snap.Format.String()
			if !snap.Exists() {
				// A push creates the repository in the pusher's format:
				// both are offered (Git checks each object-format value
				// for its own, and parses this advertisement in the
				// first), and the pusher names its own in its request.
				caps += " object-format=" + otherFormat(snap.Format).String()
			}
		}
		advertiseRefsV0(pw, snap, caps)
	}
	if err := pw.Err(); err != nil {
		h.log().Warn("writing ref advertisement", "repo", name, "err", err)
	}
}

const (
	// allow-*-sha1-in-want: any object the repository holds may be
	// wanted (a partial clone fetches missing blobs by id), as in v2.
	uploadPackCapsV0 = "side-band-64k ofs-delta shallow deepen-since deepen-not deepen-relative no-progress include-tag " +
		"allow-tip-sha1-in-want allow-reachable-sha1-in-want filter agent=" + Agent
	receivePackCaps = "report-status delete-refs side-band-64k quiet atomic ofs-delta no-thin agent=" + Agent
)

// advertiseRefsV0 writes the v0 ref advertisement: HEAD (with its symref
// capability), every ref, and peeled tags, the first line carrying caps.
func advertiseRefsV0(pw *pktline.Writer, s *repo.Snapshot, caps string) {
	target, head, hasHead := s.Head()
	if hasHead {
		caps += " symref=HEAD:" + target
	}
	first := true
	line := func(id, ref string) {
		if first {
			pw.Data([]byte(id + " " + ref + "\x00" + caps + "\n"))
			first = false
			return
		}
		pw.Line("%s %s", id, ref)
	}
	if hasHead {
		line(head.String(), "HEAD")
	}
	for _, ref := range s.RefNames() {
		h, _ := s.Ref(ref)
		line(h.String(), ref)
		if strings.HasPrefix(ref, "refs/tags/") && s.IsTag(h) {
			if p, err := s.Peel(h); err == nil {
				pw.Line("%s %s^{}", p, ref)
			}
		}
	}
	if first {
		line(s.Format.Zero().String(), "capabilities^{}")
	}
	pw.Flush()
}

// otherFormat is the object format that is not f.
func otherFormat(f oid.Format) oid.Format {
	if f == oid.SHA256 {
		return oid.SHA1
	}
	return oid.SHA256
}

func advertiseV2(pw *pktline.Writer, f oid.Format) {
	pw.Line("version 2")
	pw.Line("agent=%s", Agent)
	pw.Line("ls-refs=unborn")
	pw.Line("fetch=shallow filter")
	pw.Line("object-format=%s", f)
	pw.Flush()
}

// body returns the request body, decompressed if the client gzipped it.
func body(w http.ResponseWriter, r *http.Request) (io.Reader, error) {
	b := http.MaxBytesReader(w, r.Body, MaxRequestBody)
	if r.Header.Get("Content-Encoding") == "gzip" {
		return gzip.NewReader(b)
	}
	return b, nil
}

func noCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
	w.Header().Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	w.Header().Set("Pragma", "no-cache")
}

// notFound answers 404 with one line of text, which git shows its user as
// "remote: hetchy: …" before its own "repository … not found".
func notFound(w http.ResponseWriter, msg string) {
	http.Error(w, "hetchy: "+msg, http.StatusNotFound)
}

// missing says that a repository does not exist and how one comes to: a
// repository is created by its first push (or API commit), with no init.
func missing(name string) string {
	return fmt.Sprintf("repository %q does not exist; pushing to it creates it", name)
}

func invalidName(name string) string {
	return fmt.Sprintf("%q is not a valid repository name: up to 8 /-separated parts of letters, digits, '.', '_' and '-', each starting with a letter or digit and not ending in .git or .lock", name)
}

// refuse answers a pack request that admission refused, or whose repository
// this server is too old to read. Git does not show the body of a failed
// request for a pack, only of a ref listing, so the refusal is answered in
// the protocol (refusal), a busy one with Retry-After for anything that
// reads headers. Whether a push uses the side band its first line, a few
// hundred bytes, says; the pack after it is not read.
func (h *Handler) refuse(w http.ResponseWriter, r *http.Request, name, service string, err error) {
	var busy *repo.BusyError
	var newer *manifest.NewerFormatError
	msg := ""
	switch {
	case errors.As(err, &busy):
		h.log().Warn("request refused: no memory free for it", "repo", name, "work", busy.Work.String())
		msg = "hetchy: " + busy.Error()
		w.Header().Set("Retry-After", strconv.Itoa(int(busy.RetryAfter/time.Second)))
	case errors.As(err, &newer):
		msg = h.tooOld(name, err)
	default:
		h.fail(w, name, err)
		return
	}
	sideband := false
	if service == "git-receive-pack" {
		if in, err := body(w, r); err == nil {
			if _, first, err := pktline.NewReader(in).ReadLine(); err == nil {
				_, caps, _ := strings.Cut(first, "\x00")
				sideband = slices.Contains(strings.Fields(caps), "side-band-64k") ||
					slices.Contains(strings.Fields(caps), "side-band")
			}
		}
	}
	noCache(w)
	w.Header().Set("Content-Type", "application/x-"+service+"-result")
	refusal(pktline.NewWriter(w), sideband, msg)
}

// refusal ends a pack request's response with msg: on the error band for a
// push using the side band, which Git prints as "remote: ...", else as an
// ERR line, which it prints as "remote error: ...". Either way it fails.
func refusal(pw *pktline.Writer, sideband bool, msg string) {
	if sideband {
		pktline.NewSideband(pw, pktline.BandError).Write([]byte(msg + "\n"))
		pw.Flush()
		return
	}
	pw.Line("ERR %s", msg)
}

// tooOld logs err, a manifest.NewerFormatError, for the operator, who has to
// act on it, and returns what a Git user is told. It does not say that
// nothing was changed: a push can meet the newer format just after its own
// write (manifest.UpdateSince).
func (h *Handler) tooOld(name string, err error) string {
	h.log().Error("git request refused: this server is too old for the repository", "repo", name, "err", err)
	return fmt.Sprintf("hetchy: repository %q was written by a newer version of Hetchy than this server; the server must be updated", name)
}

func (h *Handler) fail(w http.ResponseWriter, name string, err error) {
	var newer *manifest.NewerFormatError
	switch {
	case errors.Is(err, context.Canceled):
		// The client went away; there is no one to tell.
	case errors.Is(err, repo.ErrInvalidName):
		notFound(w, invalidName(name))
	case errors.Is(err, repo.ErrNotFound):
		notFound(w, missing(name))
	case errors.As(err, &newer):
		http.Error(w, h.tooOld(name, err), http.StatusServiceUnavailable)
	default:
		h.log().Error("git request failed", "repo", name, "err", err)
		http.Error(w, serverFailed, http.StatusInternalServerError)
	}
}

const serverFailed = "hetchy: the server failed; nothing was changed by this request, so it can be retried (the server's log has the detail)"

// protocolError is an error in what the client sent.
type protocolError struct{ msg string }

func (e *protocolError) Error() string { return e.msg }

func badRequest(format string, a ...any) error {
	return &protocolError{fmt.Sprintf(format, a...)}
}
