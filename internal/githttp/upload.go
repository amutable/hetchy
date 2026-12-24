package githttp

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/pktline"
	"github.com/amutable/hetchy/internal/repo"
)

func (h *Handler) uploadPack(w http.ResponseWriter, r *http.Request, name string) {
	in, err := body(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	snap, err := h.Repos.Open(r.Context(), name)
	if err != nil {
		h.refuse(w, r, name, "git-upload-pack", err)
		return
	}
	defer snap.Close()
	if !snap.Exists() {
		notFound(w, missing(name))
		return
	}
	noCache(w)
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	pr := pktline.NewReader(in)
	pw := pktline.NewWriter(w)
	prog := &sidebandProgress{w: w, pw: pw}
	logf := func(plan *repo.FetchPlan, wrote time.Duration) {
		if plan.All {
			return // a full clone plans nothing
		}
		h.log().Info("fetch", "repo", name, "objects", len(plan.Objects),
			"commits_ms", plan.Took.Commits.Milliseconds(),
			"client_trees_ms", plan.Took.ClientTrees.Milliseconds(),
			"new_trees_ms", plan.Took.NewTrees.Milliseconds(),
			"write_ms", wrote.Milliseconds())
	}
	if protocolV2(r) {
		err = serveV2(pr, pw, snap, prog, logf)
	} else {
		err = serveV0(pr, pw, snap, prog, logf)
	}
	if err != nil {
		var pe *protocolError
		if errors.As(err, &pe) {
			pw.Line("ERR %s", pe.msg)
		} else {
			h.log().Error("upload-pack", "repo", name, "err", err)
			pw.Line("ERR internal error")
		}
	}
}

// v2request is one protocol v2 command.
type v2request struct {
	command string
	args    []string
}

func readV2(pr *pktline.Reader) (*v2request, error) {
	req := &v2request{}
	inArgs := false
	for {
		k, line, err := pr.ReadLine()
		if err != nil {
			return nil, badRequest("reading request: %v", err)
		}
		switch k {
		case pktline.Flush:
			if req.command == "" {
				return nil, badRequest("no command")
			}
			return req, nil
		case pktline.Delim:
			inArgs = true
			continue
		case pktline.ResponseEnd:
			return nil, badRequest("unexpected response-end")
		}
		switch {
		case inArgs:
			req.args = append(req.args, line)
		case strings.HasPrefix(line, "command="):
			req.command = strings.TrimPrefix(line, "command=")
		default:
			// Capabilities the client sends (agent, object-format):
			// nothing here depends on them.
		}
	}
}

// fetchLog logs a fetch planned and sent: how long planning's stages and
// writing the pack took.
type fetchLog func(plan *repo.FetchPlan, wrote time.Duration)

func serveV2(pr *pktline.Reader, pw *pktline.Writer, s *repo.Snapshot, prog *sidebandProgress, logf fetchLog) error {
	req, err := readV2(pr)
	if err != nil {
		return err
	}
	switch req.command {
	case "ls-refs":
		return lsRefs(pw, s, req.args)
	case "fetch":
		return fetchV2(pw, s, req.args, prog, logf)
	default:
		return badRequest("unknown command %q", req.command)
	}
}

func lsRefs(pw *pktline.Writer, s *repo.Snapshot, args []string) error {
	var symrefs, peel, unborn bool
	var prefixes []string
	for _, a := range args {
		switch {
		case a == "symrefs":
			symrefs = true
		case a == "peel":
			peel = true
		case a == "unborn":
			unborn = true
		case strings.HasPrefix(a, "ref-prefix "):
			prefixes = append(prefixes, strings.TrimPrefix(a, "ref-prefix "))
		}
	}
	match := func(ref string) bool {
		if len(prefixes) == 0 {
			return true
		}
		for _, p := range prefixes {
			if strings.HasPrefix(ref, p) {
				return true
			}
		}
		return false
	}
	if match("HEAD") {
		target, head, ok := s.Head()
		sym := ""
		if symrefs {
			sym = " symref-target:" + target
		}
		switch {
		case ok:
			pw.Line("%s HEAD%s", head, sym)
		case unborn && s.Manifest.Head != "":
			pw.Line("unborn HEAD%s", sym)
		}
	}
	for _, ref := range s.RefNames() {
		if !match(ref) {
			continue
		}
		h, _ := s.Ref(ref)
		extra := ""
		if peel && strings.HasPrefix(ref, "refs/tags/") && s.IsTag(h) {
			if p, err := s.Peel(h); err == nil {
				extra = " peeled:" + p.String()
			}
		}
		pw.Line("%s %s%s", h, ref, extra)
	}
	pw.Flush()
	return pw.Err()
}

// parseHash reads an object id as Git sends it: lowercase hexadecimal, 40
// digits (SHA-1) or 64 (SHA-256). An id of the other format than the
// repository's names nothing in it, and is refused where it is used.
func parseHash(s string) (oid.ID, bool) {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return oid.ID{}, false
		}
	}
	id, err := oid.ParseAny(s)
	return id, err == nil
}

// parseFetch reads the arguments of a v2 fetch command.
func parseFetch(s *repo.Snapshot, args []string) (req *repo.FetchRequest, done bool, err error) {
	req = &repo.FetchRequest{}
	for _, a := range args {
		cmd, val, _ := strings.Cut(a, " ")
		switch cmd {
		case "want", "have", "shallow":
			h, ok := parseHash(val)
			if !ok {
				return nil, false, badRequest("invalid object id %q", val)
			}
			switch cmd {
			case "want":
				if !s.Has(h) {
					return nil, false, badRequest("upload-pack: not our ref %s", h)
				}
				req.Wants = append(req.Wants, h)
			case "have":
				req.Haves = append(req.Haves, h)
			case "shallow":
				req.Shallow = append(req.Shallow, h)
			}
		case "deepen":
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return nil, false, badRequest("invalid deepen %q", val)
			}
			req.Depth = n
		case "deepen-relative":
			req.Relative = true
		case "deepen-since":
			sec, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return nil, false, badRequest("invalid deepen-since %q", val)
			}
			req.Since = time.Unix(sec, 0)
		case "deepen-not":
			req.Not = append(req.Not, val)
		case "filter":
			f, err := repo.ParseFilter(val)
			if err != nil {
				return nil, false, badRequest("%v", err)
			}
			req.Filter = f
		case "include-tag":
			req.IncludeTag = true
		case "done":
			done = true
		case "thin-pack", "no-progress", "ofs-delta", "sideband-all", "wait-for-done":
			// Accepted. Packs are never thin.
		case "want-ref", "packfile-uris":
			return nil, false, badRequest("%s is not supported", cmd)
		default:
			return nil, false, badRequest("unknown fetch argument %q", cmd)
		}
	}
	if req.Relative && req.Depth == 0 {
		return nil, false, badRequest("deepen-relative needs deepen")
	}
	return req, done, nil
}

func fetchV2(pw *pktline.Writer, s *repo.Snapshot, args []string, prog *sidebandProgress, logf fetchLog) error {
	req, done, err := parseFetch(s, args)
	if err != nil {
		return err
	}
	if len(req.Wants) == 0 {
		pw.Flush()
		return pw.Err()
	}
	plan, err := s.PlanFetch(req)
	if err != nil {
		var inv *repo.InvalidError
		if errors.As(err, &inv) {
			return badRequest("%v", inv)
		}
		return err
	}
	haves := req.Haves
	if !done {
		// Acknowledge what we share, and declare ourselves ready: this
		// server sends the pack in the same response rather than
		// negotiating further.
		pw.Line("acknowledgments")
		common := s.Common(haves)
		if len(common) == 0 {
			pw.Line("NAK")
		}
		for _, c := range common {
			pw.Line("ACK %s", c)
		}
		pw.Line("ready")
		pw.Delim()
	}
	if req.Deepens() {
		pw.Line("shallow-info")
		for _, h := range plan.Shallow {
			pw.Line("shallow %s", h)
		}
		for _, h := range plan.Unshallow {
			pw.Line("unshallow %s", h)
		}
		pw.Delim()
	}
	pw.Line("packfile")
	// Progress goes in the packfile section, on side band 2.
	if !slices.Contains(args, "no-progress") {
		plan.Progress = prog.report
	}
	start := time.Now()
	if err := s.WritePlan(pktline.NewSideband(pw, pktline.BandData), plan); err != nil {
		return err
	}
	logf(plan, time.Since(start))
	pw.Flush()
	return pw.Err()
}

// serveV0 answers a stateless v0 upload-pack request. Without multi_ack,
// each round answers ACK for a common commit (after which the client sends
// done) or NAK; the round with done also carries the pack.
//
// A shallow or filtered fetch sends, after its wants, the client's shallow
// commits, how to deepen (deepen, deepen-since, deepen-not; deepen-relative
// as a capability) and a filter, as Git's upload-pack takes them. When it
// deepens, every response starts with the new shallow boundary (shallow,
// then unshallow lines, and a flush) before the acknowledgement, as Git
// sends it: the client's first request, with no haves, asks for that
// alone.
func serveV0(pr *pktline.Reader, pw *pktline.Writer, s *repo.Snapshot, prog *sidebandProgress, logf fetchLog) error {
	var wants, haves []oid.ID
	var caps []string
	req := &repo.FetchRequest{}
	done := false
	sawFlush := false
	// needsOnly: the request ended right after its wants (and shallow and
	// deepen lines): a deepening client asking for the shallow boundary
	// alone, which Git's upload-pack answers with nothing after it.
	needsOnly := false
	for !done {
		k, line, err := pr.ReadLine()
		if err == io.EOF && sawFlush {
			needsOnly = len(haves) == 0
			break
		}
		if err != nil {
			return badRequest("reading request: %v", err)
		}
		if k == pktline.Flush {
			if sawFlush {
				break
			}
			sawFlush = true
			continue
		}
		if k != pktline.Data {
			return badRequest("unexpected %v packet", k)
		}
		cmd, val, _ := strings.Cut(line, " ")
		switch cmd {
		case "want":
			id, rest, _ := strings.Cut(val, " ")
			h, ok := parseHash(id)
			if !ok {
				return badRequest("invalid object id %q", id)
			}
			if !s.Has(h) {
				return badRequest("upload-pack: not our ref %s", h)
			}
			if len(wants) == 0 {
				caps = strings.Fields(rest)
			}
			wants = append(wants, h)
		case "have":
			h, ok := parseHash(val)
			if !ok {
				return badRequest("invalid object id %q", val)
			}
			haves = append(haves, h)
		case "done":
			done = true
		case "shallow":
			h, ok := parseHash(val)
			if !ok {
				return badRequest("invalid object id %q", val)
			}
			req.Shallow = append(req.Shallow, h)
		case "deepen":
			n, err := strconv.Atoi(val)
			if err != nil || n <= 0 {
				return badRequest("invalid deepen %q", val)
			}
			req.Depth = n
		case "deepen-since":
			sec, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return badRequest("invalid deepen-since %q", val)
			}
			req.Since = time.Unix(sec, 0)
		case "deepen-not":
			req.Not = append(req.Not, val)
		case "filter":
			f, err := repo.ParseFilter(val)
			if err != nil {
				return badRequest("%v", err)
			}
			req.Filter = f
		default:
			return badRequest("unexpected line %q", line)
		}
	}
	if len(wants) == 0 {
		return nil
	}
	req.Wants, req.Haves = wants, haves
	req.IncludeTag = slices.Contains(caps, "include-tag")
	req.Relative = slices.Contains(caps, "deepen-relative")
	if req.Relative && req.Depth == 0 {
		return badRequest("deepen-relative needs deepen")
	}

	// The plan is needed now for the shallow boundary, else only with
	// the pack.
	var plan *repo.FetchPlan
	if req.Deepens() || done {
		var err error
		if plan, err = s.PlanFetch(req); err != nil {
			var inv *repo.InvalidError
			if errors.As(err, &inv) {
				return badRequest("%v", inv)
			}
			return err
		}
	}
	if req.Deepens() {
		for _, h := range plan.Shallow {
			pw.Line("shallow %s", h)
		}
		for _, h := range plan.Unshallow {
			pw.Line("unshallow %s", h)
		}
		pw.Flush()
	}
	if needsOnly {
		return pw.Err()
	}
	common := s.Common(haves)
	if len(common) > 0 {
		pw.Line("ACK %s", common[len(common)-1])
	} else {
		pw.Line("NAK")
	}
	if !done {
		return pw.Err()
	}
	var out io.Writer = &rawWriter{pw}
	sideband := slices.Contains(caps, "side-band-64k")
	if sideband {
		out = pktline.NewSideband(pw, pktline.BandData)
		if !slices.Contains(caps, "no-progress") {
			plan.Progress = prog.report
		}
	}
	start := time.Now()
	if err := s.WritePlan(out, plan); err != nil {
		return err
	}
	logf(plan, time.Since(start))
	if sideband {
		pw.Flush()
	}
	return pw.Err()
}

// rawWriter writes bytes as they are, after any packets written so far.
type rawWriter struct{ pw *pktline.Writer }

func (r *rawWriter) Write(p []byte) (int, error) { return r.pw.Raw(p) }
