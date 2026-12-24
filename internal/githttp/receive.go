package githttp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/pktline"
	"github.com/amutable/hetchy/internal/repo"
)

type pushRequest struct {
	cmds []repo.Command
	caps map[string]bool
}

func readCommands(pr *pktline.Reader) (*pushRequest, error) {
	req := &pushRequest{caps: map[string]bool{}}
	for {
		k, line, err := pr.ReadLine()
		if err != nil {
			return nil, badRequest("reading commands: %v", err)
		}
		if k == pktline.Flush {
			return req, nil
		}
		if k != pktline.Data {
			return nil, badRequest("unexpected %v packet", k)
		}
		if len(req.cmds) == 0 {
			var caps string
			line, caps, _ = strings.Cut(line, "\x00")
			for _, c := range strings.Fields(caps) {
				req.caps[c] = true
			}
		}
		if strings.HasPrefix(line, "shallow ") || strings.HasPrefix(line, "push-cert") {
			return nil, badRequest("%s is not supported", strings.Fields(line)[0])
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, badRequest("invalid command %q", line)
		}
		old, ok1 := parseHash(f[0])
		nw, ok2 := parseHash(f[1])
		if !ok1 || !ok2 || old.Format() != nw.Format() {
			return nil, badRequest("invalid command %q", line)
		}
		req.cmds = append(req.cmds, repo.Command{Old: old, New: nw, Ref: f[2]})
		if len(req.cmds) > 10000 {
			return nil, badRequest("too many commands")
		}
	}
}

// unknownFormat stands for an object format a pusher names that Hetchy
// does not know.
const unknownFormat = oid.Format(255)

// objectFormat is the format the pusher's repository is in: the one it
// names (object-format=), or SHA-1 for a client that names none, as Git
// reads a request without one.
func (r *pushRequest) objectFormat() oid.Format {
	for c := range r.caps {
		if name, ok := strings.CutPrefix(c, "object-format="); ok {
			if f, err := oid.ParseFormat(name); err == nil {
				return f
			}
			return unknownFormat // refused by Push
		}
	}
	return oid.SHA1
}

// commits says "1 commit" or "n commits".
func commits(n int) string {
	if n == 1 {
		return "1 commit"
	}
	return fmt.Sprintf("%d commits", n)
}

// nonFastForwardNotices describes, for the pusher, what became of each
// branch update that rewrites history: applied (with a warning, or as
// confirmed), awaiting confirmation (what it would do and how to confirm
// it), or refused.
func nonFastForwardNotices(results []repo.Result, policy repo.NonFastForwardPolicy) string {
	var b strings.Builder
	for _, res := range results {
		if !res.NonFastForward {
			continue
		}
		from, to := res.Old.String()[:12], res.New.String()[:12]
		switch {
		case res.AwaitsConfirm:
			fmt.Fprintf(&b, "hetchy: %s: this push rewrites the branch from %s to %s,\n"+
				"hetchy: taking %s off it, so it was not applied.\n"+
				"hetchy: To do it, push the same again within a minute. To keep those commits,\n"+
				"hetchy: fetch and merge or rebase onto them instead.\n",
				res.Ref, from, to, commits(res.Removed))
		case res.Err == "" && policy == repo.ConfirmNonFastForward:
			fmt.Fprintf(&b, "hetchy: %s: force push confirmed: the branch moved from %s to %s,\n"+
				"hetchy: and %s came off it.\n",
				res.Ref, from, to, commits(res.Removed))
		case res.Err == "":
			fmt.Fprintf(&b, "hetchy: warning: %s: the branch was rewritten from %s to %s,\n"+
				"hetchy: warning: and %s came off it. This server accepts such pushes;\n"+
				"hetchy: warning: its operator can require them to be confirmed, or refuse them.\n",
				res.Ref, from, to, commits(res.Removed))
		case res.Err == "non-fast-forward":
			fmt.Fprintf(&b, "hetchy: %s: this server refuses pushes that rewrite a branch, and this one\n"+
				"hetchy: (from %s to %s) would take %s off it.\n",
				res.Ref, from, to, commits(res.Removed))
		}
	}
	return b.String()
}

func (h *Handler) receivePack(w http.ResponseWriter, r *http.Request, name string) {
	in, err := body(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	br := bufio.NewReaderSize(in, 64<<10)
	pr := pktline.NewReader(br)
	req, err := readCommands(pr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// A pack follows the commands unless every command deletes.
	var pack io.Reader
	if _, err := br.Peek(1); err == nil {
		pack = br
	}
	who := ""
	if id, ok := auth.FromContext(r.Context()); ok {
		who = id.Email
	}
	// Progress goes to a client that reads side band 2 and did not ask for
	// quiet; it starts the response once the pack has been read.
	ctx := r.Context()
	prog := &sidebandProgress{w: w}
	if req.caps["side-band-64k"] && req.caps["report-status"] && !req.caps["quiet"] {
		ctx = repo.WithProgress(ctx, prog.report)
	}
	results, err := h.Repos.Push(ctx, name, req.cmds, pack, repo.PushOptions{
		Atomic:         req.caps["atomic"],
		NonFastForward: h.NonFastForward,
		Pusher:         who,
		ObjectFormat:   req.objectFormat(),
	})
	unpack := "ok"
	var help []string
	var pe *repo.PackError
	var newer *manifest.NewerFormatError
	switch {
	case errors.As(err, &pe):
		f := unpackMessage(pe.Err)
		unpack, help = f.status, f.help
		if f.internal {
			h.log().Error("push failed: could not take the pack", "repo", name, "email", who, "err", pe.Err)
		} else {
			h.log().Warn("push refused: bad pack", "repo", name, "email", who, "reason", f.status, "err", pe.Err)
		}
		results = make([]repo.Result, len(req.cmds))
		for i, c := range req.cmds {
			results[i] = repo.Result{Ref: c.Ref, Err: "unpacker error"}
		}
	case errors.As(err, &newer):
		// In the protocol, as refuse answers: Git shows no body of a push's
		// failed request. The ref listing, which would have said so, may
		// have come from a newer instance.
		refusal(prog.writer(), req.caps["side-band-64k"], h.tooOld(name, err))
		return
	case err != nil && prog.started():
		// Too late for an HTTP status: say it on band 3, which Git shows
		// as an error from the remote, and ends the push with.
		h.log().Error("git request failed", "repo", name, "err", err)
		pw := prog.writer()
		pktline.NewSideband(pw, pktline.BandError).Write([]byte(serverFailed + "\n"))
		pw.Flush()
		return
	case err != nil:
		h.fail(w, name, err)
		return
	}

	if !req.caps["report-status"] {
		noCache(w)
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		return
	}
	pw := prog.writer()
	report := pw
	if req.caps["side-band-64k"] {
		report = pktline.NewWriter(pktline.NewSideband(pw, pktline.BandData))
		// Git shows band-2 text as "remote: …" lines.
		notices := nonFastForwardNotices(results, h.NonFastForward)
		for _, l := range help {
			notices += "hetchy: " + l + "\n"
		}
		if notices != "" {
			pktline.NewSideband(pw, pktline.BandProgress).Write([]byte(notices))
		}
	}
	for _, res := range results {
		if res.NonFastForward {
			h.log().Warn("non-fast-forward push", "repo", name, "ref", res.Ref,
				"old", res.Old.String(), "new", res.New.String(), "removed", res.Removed,
				"accepted", res.Err == "", "awaits_confirm", res.AwaitsConfirm, "email", who)
		}
	}
	report.Line("unpack %s", unpack)
	for _, res := range results {
		if res.Err == "" {
			report.Line("ok %s", res.Ref)
		} else {
			report.Line("ng %s %s", res.Ref, res.Err)
		}
	}
	report.Flush()
	if report != pw {
		pw.Flush()
	}
	if err := pw.Err(); err != nil {
		h.log().Warn("writing push report", "repo", name, "err", err)
	}
}
