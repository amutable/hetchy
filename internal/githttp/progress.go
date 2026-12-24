package githttp

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/amutable/hetchy/internal/pktline"
)

// progressInterval is the shortest time between two progress lines of one
// stage, besides its last.
const progressInterval = 250 * time.Millisecond

// sidebandProgress tells a client how the server's work goes, on side band
// 2, which Git shows as "remote: …" lines, in the form of Git's own
// progress meters:
//
//	Resolving deltas:  41% (412/1000)
//	Resolving deltas: 100% (1000/1000), done.
//
// For a push (pw nil until then), the first line starts the response, so
// it must come after the request body has been read (repo.WritePack's
// indexing reads it through first); once started, the rest of the response
// goes to pw. For a fetch, pw is the response already under way.
type sidebandProgress struct {
	w       http.ResponseWriter
	mu      sync.Mutex
	pw      *pktline.Writer
	stage   string
	last    time.Time
	lastPct int64
}

// started reports whether the response has begun.
func (p *sidebandProgress) started() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pw != nil
}

// writer starts the response if it has not begun, and returns its writer.
func (p *sidebandProgress) writer() *pktline.Writer {
	if p.pw == nil {
		noCache(p.w)
		p.w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		p.pw = pktline.NewWriter(p.w)
	}
	return p.pw
}

// report is a repo.Progress.
func (p *sidebandProgress) report(stage string, done, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	final := total > 0 && done >= total
	pct := int64(-1)
	if total > 0 {
		pct = done * 100 / total
	}
	if !final && stage == p.stage && (pct == p.lastPct || now.Sub(p.last) < progressInterval) {
		return
	}
	p.stage, p.last, p.lastPct = stage, now, pct
	var line string
	if total > 0 {
		line = fmt.Sprintf("%s: %3d%% (%d/%d)", stage, pct, done, total)
	} else {
		line = fmt.Sprintf("%s: %d", stage, done)
	}
	if final {
		line += ", done.\n"
	} else {
		line += "\r"
	}
	pktline.NewSideband(p.writer(), pktline.BandProgress).Write([]byte(line))
	http.NewResponseController(p.w).Flush()
}
