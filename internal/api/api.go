// Package api serves Hetchy's JSON API, as api/openapi.yaml describes it.
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/filemode"

	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
)

// DefaultMaxBody bounds a request body unless Handler.MaxBody says
// otherwise. Cloud Run refuses HTTP/1 requests over 32 MiB anyway; HTTP/2
// deployments can raise it.
const DefaultMaxBody = 32 << 20

// DefaultMaxUpload bounds a multipart commit's body, files and all,
// unless Handler.MaxUpload says otherwise. Each file is also bounded by the
// object limit, as in a push.
const DefaultMaxUpload = 2 << 30

// Handler serves /api/v1/.
type Handler struct {
	Repos *repo.Repos
	Log   *slog.Logger
	// MaxBody bounds a JSON commit request's body (and the commit part of
	// a multipart one); zero means DefaultMaxBody.
	MaxBody int64
	// MaxUpload bounds a multipart commit's whole body; zero means
	// DefaultMaxUpload.
	MaxUpload int64
}

func (h *Handler) maxBody() int64 {
	if h.MaxBody > 0 {
		return h.MaxBody
	}
	return DefaultMaxBody
}

func (h *Handler) maxUpload() int64 {
	if h.MaxUpload > 0 {
		return h.MaxUpload
	}
	return DefaultMaxUpload
}

const prefix = "/api/v1/repos/"

// request is the response writer with what fail needs to explain and log
// a failure: the request and the repository it names.
type request struct {
	http.ResponseWriter
	r    *http.Request
	repo string
}

func (h *Handler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	req := &request{ResponseWriter: rw, r: r}
	var w http.ResponseWriter = req
	if r.URL.Path == "/api/v1/gc" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" /api/v1/gc", nil)
			return
		}
		h.gcAll(w, r)
		return
	}
	// The repository name is one URL-encoded segment: route on the raw path.
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path, nil)
		return
	}
	enc, op, ok := strings.Cut(rest, "/")
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path+
			" (repository operations are at /api/v1/repos/{repo}/{operation}, the name URL-encoded as one segment)", nil)
		return
	}
	name, err := url.PathUnescape(enc)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the repository name is not validly URL-encoded", nil)
		return
	}
	if !repo.ValidName(name) {
		writeError(w, http.StatusBadRequest, "invalid_request", invalidName(name), nil)
		return
	}
	req.repo = name
	route := r.Method + " " + op
	// Commits and reads of objects reserve memory before they open the
	// repository or read the request.
	if work, ok := map[string]repo.Work{"POST commits": repo.Push, "GET tree": repo.Fetch, "GET blob": repo.Fetch}[route]; ok {
		release, err := h.Repos.Admit(r.Context(), work)
		if err != nil {
			h.fail(w, err)
			return
		}
		defer release()
	}
	switch route {
	case "POST commits":
		h.commit(w, r, name)
	case "GET resolve":
		h.resolve(w, r, name)
	case "GET tree":
		h.tree(w, r, name)
	case "GET blob":
		h.blob(w, r, name)
	case "POST gc":
		rep, err := h.Repos.GC(r.Context(), name)
		if err != nil {
			h.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, gcReport(rep))
	default:
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path, nil)
	}
}

func invalidName(name string) string {
	return fmt.Sprintf("%q is not a valid repository name: up to 8 /-separated parts of letters, digits, '.', '_' and '-', "+
		"each starting with a letter or digit and not ending in .git or .lock", name)
}

type gcResult struct {
	Repo         string   `json:"repo"`
	Deleted      []string `json:"deleted"`
	Listed       int      `json:"listed"`
	Young        int      `json:"young"`
	Retired      int      `json:"retired"`
	Consolidated int      `json:"consolidated"`
}

func gcReport(r *repo.GCReport) gcResult {
	out := gcResult{Repo: r.Repo, Deleted: r.Deleted, Listed: r.Listed, Young: r.Young,
		Retired: r.Retired, Consolidated: r.Consolidated}
	if out.Deleted == nil {
		out.Deleted = []string{}
	}
	return out
}

// gcAll collects garbage in every repository.
func (h *Handler) gcAll(w http.ResponseWriter, r *http.Request) {
	names, err := h.Repos.List(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	out := []gcResult{}
	// One repository that cannot be collected is no reason to leave the
	// rest: the first such error is the answer once all have been tried.
	var failed error
	for _, n := range names {
		rep, err := h.Repos.GC(r.Context(), n)
		if err != nil {
			err = fmt.Errorf("collecting %s: %w", n, err)
			if r.Context().Err() != nil {
				h.fail(w, err)
				return
			}
			if failed == nil {
				failed = err
			} else {
				h.log().Error("collecting garbage", "err", err)
			}
			continue
		}
		out = append(out, gcReport(rep))
	}
	if failed != nil {
		h.fail(w, failed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": out})
}

// errorBody is the Error schema. Its fields are built as a map so that a
// conflict's currentHead is written even when it is null.
type errorBody struct {
	Error json.RawMessage `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, msg string, current *oid.ID) {
	fields := map[string]any{"code": code, "message": msg}
	if current != nil {
		if current.IsZero() {
			fields["currentHead"] = nil
		} else {
			fields["currentHead"] = current.String()
		}
	}
	b, _ := json.Marshal(fields)
	writeJSON(w, status, errorBody{Error: b})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func (h *Handler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

// fail answers err with the status and code the API documents for it, and
// logs what an operator should see.
func (h *Handler) fail(w http.ResponseWriter, err error) {
	var conflict *repo.ConflictError
	var inv *repo.InvalidError
	var format *repo.FormatMismatchError
	var tooBig *http.MaxBytesError
	var tooLarge *repo.ObjectTooLargeError
	var busy *repo.BusyError
	var newer *manifest.NewerFormatError
	req, _ := w.(*request)
	attrs := []any{"err", err}
	name := ""
	if req != nil {
		name = req.repo
		attrs = append(attrs, "method", req.r.Method, "path", req.r.URL.Path, "repo", req.repo)
		if id, ok := auth.FromContext(req.r.Context()); ok {
			attrs = append(attrs, "email", id.Email)
		}
	}
	switch {
	case errors.As(err, &busy):
		h.log().Warn("api request refused: no memory free for it", attrs...)
		w.Header().Set("Retry-After", strconv.Itoa(int(busy.RetryAfter/time.Second)))
		writeError(w, http.StatusServiceUnavailable, "unavailable",
			"this server is busy: it is serving as many requests as its memory allows; nothing was done, so retry after the Retry-After seconds", nil)
	case errors.Is(err, context.Canceled):
		// The client went away; there is no one to tell.
	case errors.As(err, &conflict):
		writeError(w, http.StatusConflict, "conflict", err.Error(), &conflict.Current)
	case errors.As(err, &inv), errors.As(err, &format):
		writeError(w, http.StatusUnprocessableEntity, "unprocessable", err.Error(), nil)
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large",
			fmt.Sprintf("request body over %d bytes; send files as they are in a multipart commit, or push large changes with git", tooBig.Limit), nil)
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large",
			fmt.Sprintf("a file is over this server's limit of %d bytes for one file", tooLarge.Limit), nil)
	case errors.Is(err, repo.ErrNothingToCommit):
		writeError(w, http.StatusUnprocessableEntity, "nothing_to_commit", err.Error(), nil)
	case errors.Is(err, repo.ErrIdempotencyKeyReused):
		writeError(w, http.StatusUnprocessableEntity, "idempotency_key_reused", err.Error(), nil)
	case errors.Is(err, repo.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found",
			fmt.Sprintf("repository %q does not exist; a commit to it creates it", name), nil)
	case errors.Is(err, repo.ErrRevNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error(), nil)
	case errors.Is(err, repo.ErrNotADirectory), errors.Is(err, repo.ErrNotAFile):
		writeError(w, http.StatusUnprocessableEntity, "unprocessable", err.Error(), nil)
	case errors.Is(err, repo.ErrInvalidName):
		writeError(w, http.StatusBadRequest, "invalid_request", invalidName(name), nil)
	case errors.Is(err, manifest.ErrContention):
		h.log().Warn("api request: repository too busy", attrs...)
		writeError(w, http.StatusServiceUnavailable, "unavailable",
			"the repository is busy with other writes, and this one was not made; retry it (with the same idempotency key)", nil)
	case errors.Is(err, manifest.ErrTooSlow):
		h.log().Warn("api request: write took too long", attrs...)
		writeError(w, http.StatusServiceUnavailable, "unavailable",
			"the write took too long, and was not made; retry it (with the same idempotency key)", nil)
	case errors.As(err, &newer):
		// Not said: that nothing was changed. A write can meet the newer
		// format just after landing (manifest.UpdateSince).
		h.log().Error("api request refused: this server is too old for the repository", attrs...)
		writeError(w, http.StatusServiceUnavailable, "unavailable",
			fmt.Sprintf("repository %q was written by a newer version of Hetchy than this server; the server must be updated", newer.Repo), nil)
	default:
		h.log().Error("api request failed", attrs...)
		writeError(w, http.StatusInternalServerError, "internal",
			"the server failed; nothing was changed by this request, so it can be retried (the server's log has the detail)", nil)
	}
}

// Wire types, as in api/openapi.yaml.

type signature struct {
	Name  string     `json:"name"`
	Email string     `json:"email"`
	Date  *time.Time `json:"date,omitempty"`
}

type change struct {
	Op       string  `json:"op"`
	Path     string  `json:"path"`
	Content  *string `json:"content,omitempty"`
	Encoding string  `json:"encoding,omitempty"`
	Mode     string  `json:"mode,omitempty"`
}

type commitRequest struct {
	Branch         string          `json:"branch"`
	ExpectedHead   json.RawMessage `json:"expectedHead,omitempty"`
	IdempotencyKey string          `json:"idempotencyKey,omitempty"`
	Message        string          `json:"message"`
	Author         *signature      `json:"author"`
	Committer      *signature      `json:"committer,omitempty"`
	Changes        []change        `json:"changes"`
	AllowEmpty     bool            `json:"allowEmpty,omitempty"`
	ObjectFormat   string          `json:"objectFormat,omitempty"`
}

type commitResult struct {
	Commit   string  `json:"commit"`
	Tree     string  `json:"tree"`
	Parent   *string `json:"parent"`
	Branch   string  `json:"branch"`
	Replayed bool    `json:"replayed"`
	Created  bool    `json:"created"`
}

func badRequest(w http.ResponseWriter, format string, a ...any) {
	writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf(format, a...), nil)
}

// decodeCommit reads one JSON commit request from r, at most limit bytes,
// answering w itself if it cannot.
func (h *Handler) decodeCommit(w http.ResponseWriter, r io.Reader, limit int64) (*commitRequest, bool) {
	dec := json.NewDecoder(http.MaxBytesReader(w, io.NopCloser(r), limit))
	dec.DisallowUnknownFields()
	var in commitRequest
	if err := dec.Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.fail(w, err)
			return nil, false
		}
		badRequest(w, "invalid JSON: %s", strings.TrimPrefix(err.Error(), "json: "))
		return nil, false
	}
	if dec.More() {
		badRequest(w, "trailing data after the JSON object")
		return nil, false
	}
	return &in, true
}

func (h *Handler) commit(w http.ResponseWriter, r *http.Request, name string) {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		h.commitMultipart(w, r, name)
		return
	}
	if !strings.HasPrefix(ct, "application/json") {
		badRequest(w, "Content-Type must be application/json or multipart/form-data")
		return
	}
	in, ok := h.decodeCommit(w, r.Body, h.maxBody())
	if !ok {
		return
	}
	req, err := toCommitRequest(in, r.Header.Get("Idempotency-Key"), false)
	if err != nil {
		badRequest(w, "%v", err)
		return
	}
	h.makeCommit(w, r, name, req)
}

// commitMultipart takes a commit whose files come as they are: a first
// part, commit, holding the JSON request with no file contents, then a
// part for each put, named by its path, holding the file's bytes. Each
// file is staged as it arrives (repo.Upload), so none is held whole.
func (h *Handler) commitMultipart(w http.ResponseWriter, r *http.Request, name string) {
	r.Body = http.MaxBytesReader(w, r.Body, h.maxUpload())
	parts, err := r.MultipartReader()
	if err != nil {
		badRequest(w, "invalid multipart request: %v", err)
		return
	}
	first, err := parts.NextPart()
	if err != nil || first.FormName() != "commit" {
		badRequest(w, "the first part must be named commit, holding the JSON commit request")
		return
	}
	in, ok := h.decodeCommit(w, first, h.maxBody())
	if !ok {
		return
	}
	req, err := toCommitRequest(in, r.Header.Get("Idempotency-Key"), true)
	if err != nil {
		badRequest(w, "%v", err)
		return
	}
	// Which change each part is for: a put, by its path as given.
	want := map[string]int{}
	for i, c := range in.Changes {
		if c.Op == "put" {
			want[c.Path] = i
		}
	}
	up := h.Repos.NewUpload(r.Context(), name)
	defer up.Close()
	for {
		p, err := parts.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				h.fail(w, err)
				return
			}
			badRequest(w, "invalid multipart request: %v", err)
			return
		}
		i, ok := want[p.FormName()]
		if !ok {
			badRequest(w, "part %q is not the path of a put in changes, or comes twice", p.FormName())
			return
		}
		delete(want, p.FormName())
		body, err := up.Add(p)
		if err != nil {
			h.fail(w, err)
			return
		}
		req.Changes[i].Body = body
	}
	for path := range want {
		badRequest(w, "no part holds the content of the put of %q", path)
		return
	}
	h.makeCommit(w, r, name, req)
}

// makeCommit makes req and answers with what it did.
func (h *Handler) makeCommit(w http.ResponseWriter, r *http.Request, name string, req repo.CommitRequest) {
	res, err := h.Repos.Commit(r.Context(), name, req)
	if err != nil {
		h.fail(w, err)
		return
	}
	out := commitResult{
		Commit: res.Commit.String(), Tree: res.Tree.String(),
		Branch: res.Branch, Replayed: res.Replayed, Created: res.Created,
	}
	if res.Replayed {
		// The record holds only the commit; read the rest from it.
		snap, err := h.Repos.Open(r.Context(), name)
		if err != nil {
			h.fail(w, err)
			return
		}
		defer snap.Close()
		c, err := snap.Commit(res.Commit)
		if err != nil {
			h.fail(w, err)
			return
		}
		out.Tree = c.Tree.String()
		if len(c.Parents) > 0 {
			res.Parent = c.Parents[0]
		}
	}
	if !res.Parent.IsZero() {
		p := res.Parent.String()
		out.Parent = &p
	}
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, out)
}

// toCommitRequest checks a JSON commit request and converts it. With
// parts, the files' contents come in parts of their own: a put must have
// none here, and its Body is filled in later.
func toCommitRequest(in *commitRequest, headerKey string, parts bool) (repo.CommitRequest, error) {
	req := repo.CommitRequest{
		Branch:         in.Branch,
		IdempotencyKey: in.IdempotencyKey,
		Message:        in.Message,
		AllowEmpty:     in.AllowEmpty,
	}
	switch {
	case headerKey != "" && in.IdempotencyKey != "" && headerKey != in.IdempotencyKey:
		return req, errors.New("the Idempotency-Key header and idempotencyKey differ")
	case headerKey != "":
		req.IdempotencyKey = headerKey
	}
	if len(in.ExpectedHead) > 0 {
		var s *string
		if err := json.Unmarshal(in.ExpectedHead, &s); err != nil {
			return req, errors.New("expectedHead must be an object id or null")
		}
		var h oid.ID
		if s != nil {
			id, err := oid.ParseAny(*s)
			if err != nil || !isLowerHex(*s) {
				return req, errors.New("expectedHead must be a lowercase object id (64 hex digits in a SHA-256 repository, 40 in a SHA-1 one) or null")
			}
			h = id
		}
		req.Expect = &h
	}
	if in.ObjectFormat != "" {
		f, err := oid.ParseFormat(in.ObjectFormat)
		if err != nil {
			return req, errors.New("objectFormat must be sha256 or sha1")
		}
		req.ObjectFormat = f
	}
	if in.Author == nil {
		return req, errors.New("author is required")
	}
	req.Author = toSignature(in.Author)
	if in.Committer != nil {
		c := toSignature(in.Committer)
		req.Committer = &c
	}
	if in.Changes == nil {
		return req, errors.New("changes is required (it may be empty with allowEmpty)")
	}
	for i, c := range in.Changes {
		switch c.Op {
		case "delete":
			if c.Content != nil || c.Encoding != "" || c.Mode != "" {
				return req, fmt.Errorf("changes[%d]: a delete takes only a path", i)
			}
			req.Changes = append(req.Changes, repo.Change{Delete: true, Path: c.Path})
		case "put":
			var data []byte
			switch {
			case parts && (c.Content != nil || c.Encoding != ""):
				return req, fmt.Errorf("changes[%d]: in a multipart commit a put's content comes in the part named by its path, not in content", i)
			case parts:
			case c.Content == nil:
				return req, fmt.Errorf("changes[%d]: a put needs content", i)
			case c.Encoding == "" || c.Encoding == "utf-8":
				data = []byte(*c.Content)
			case c.Encoding == "base64":
				var err error
				if data, err = base64.StdEncoding.DecodeString(*c.Content); err != nil {
					return req, fmt.Errorf("changes[%d]: content is not valid base64", i)
				}
			default:
				return req, fmt.Errorf("changes[%d]: encoding must be utf-8 or base64", i)
			}
			mode := filemode.Regular
			switch c.Mode {
			case "", "100644":
			case "100755":
				mode = filemode.Executable
			case "120000":
				mode = filemode.Symlink
			default:
				return req, fmt.Errorf("changes[%d]: mode must be 100644, 100755, or 120000", i)
			}
			req.Changes = append(req.Changes, repo.Change{Path: c.Path, Content: data, Mode: mode})
		default:
			return req, fmt.Errorf("changes[%d]: op must be put or delete", i)
		}
	}
	return req, nil
}

func toSignature(s *signature) repo.Signature {
	out := repo.Signature{Name: s.Name, Email: s.Email}
	if s.Date != nil {
		out.When = *s.Date
	}
	return out
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// open opens a repository for reading and resolves the request's rev.
func (h *Handler) open(w http.ResponseWriter, r *http.Request, name string) (*repo.Snapshot, oid.ID, bool) {
	snap, err := h.Repos.Open(r.Context(), name)
	if err != nil {
		h.fail(w, err)
		return nil, oid.ID{}, false
	}
	if !snap.Exists() {
		snap.Close()
		h.fail(w, repo.ErrNotFound)
		return nil, oid.ID{}, false
	}
	rev := r.URL.Query().Get("rev")
	if rev == "" {
		rev = "HEAD"
	}
	commit, err := snap.Resolve(rev)
	if err != nil {
		snap.Close()
		h.fail(w, err)
		return nil, oid.ID{}, false
	}
	return snap, commit, true
}

func (h *Handler) resolve(w http.ResponseWriter, r *http.Request, name string) {
	snap, commit, ok := h.open(w, r, name)
	if !ok {
		return
	}
	defer snap.Close()
	tree, err := snap.CommitTree(commit)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"commit": commit.String(), "tree": tree.String()})
}

type treeEntry struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	ID   string `json:"id"`
	Size *int64 `json:"size,omitempty"`
}

func modeString(m filemode.FileMode) string { return fmt.Sprintf("%06o", uint32(m)) }

func (h *Handler) tree(w http.ResponseWriter, r *http.Request, name string) {
	q := r.URL.Query()
	recursive := false
	if v := q.Get("recursive"); v != "" {
		var err error
		if recursive, err = strconv.ParseBool(v); err != nil {
			badRequest(w, "recursive must be true or false")
			return
		}
	}
	snap, commit, ok := h.open(w, r, name)
	if !ok {
		return
	}
	defer snap.Close()
	path, err := repo.CleanPath(q.Get("path"))
	if err != nil {
		h.fail(w, err)
		return
	}
	entries, truncated, err := snap.List(commit, path, recursive)
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]treeEntry, len(entries))
	for i, e := range entries {
		out[i] = treeEntry{Path: e.Path, Name: e.Name, Mode: modeString(e.Mode), Type: e.Type, ID: e.ID.String()}
		if e.Type == "blob" {
			size := e.Size
			out[i].Size = &size
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"commit": commit.String(), "path": path, "entries": out, "truncated": truncated,
	})
}

func (h *Handler) blob(w http.ResponseWriter, r *http.Request, name string) {
	q := r.URL.Query()
	format := q.Get("format")
	if format != "" && format != "raw" && format != "json" {
		badRequest(w, "format must be raw or json")
		return
	}
	if q.Get("path") == "" {
		badRequest(w, "path is required")
		return
	}
	snap, commit, ok := h.open(w, r, name)
	if !ok {
		return
	}
	defer snap.Close()
	e, rc, err := snap.Blob(commit, q.Get("path"))
	if err != nil {
		h.fail(w, err)
		return
	}
	defer rc.Close()
	w.Header().Set("X-Hetchy-Commit", commit.String())
	w.Header().Set("ETag", `"`+e.ID.String()+`"`)
	if format == "json" {
		data, err := io.ReadAll(rc)
		if err != nil {
			h.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"commit": commit.String(), "path": e.Path, "id": e.ID.String(),
			"mode": modeString(e.Mode), "size": e.Size,
			"content": base64.StdEncoding.EncodeToString(data),
		})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(e.Size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	io.Copy(w, rc)
}
