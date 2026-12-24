package githttp

import (
	"errors"
	"fmt"

	"github.com/amutable/hetchy/internal/repo"
)

// unpackFailure is what a pusher is told when their pack cannot be taken:
// a one-line status, which git shows as "error: remote unpack failed:
// <status>", and lines of help, shown before it as "remote: hetchy: …".
// internal reports a failure that is the server's, not the push's.
type unpackFailure struct {
	status   string
	help     []string
	internal bool
}

func unpackMessage(err error) unpackFailure {
	var tooLarge *repo.ObjectTooLargeError
	var bad *repo.BadPackError
	var client *repo.ClientReadError
	var storeErr *repo.StoreError
	switch {
	case errors.As(err, &tooLarge):
		return unpackFailure{
			status: fmt.Sprintf("an object of %s is over this server's limit of %s",
				humanBytes(tooLarge.Size), humanBytes(tooLarge.Limit)),
			help: []string{
				fmt.Sprintf("this push has an object (a file, or a version of one) of %s, and this server", humanBytes(tooLarge.Size)),
				fmt.Sprintf("takes objects of up to %s. To list the largest in your history (bytes, id, path):", humanBytes(tooLarge.Limit)),
				"  git rev-list --objects --all | git cat-file --batch-check='%(objectsize) %(objectname) %(rest)' | sort -n | tail",
			},
		}
	case errors.Is(err, repo.ErrUploadTooSlow):
		return unpackFailure{
			status: "the push took over an hour to upload",
			help: []string{
				"a push must finish uploading within an hour; push less at a time,",
				"for example older history first: git push <remote> <commit>:refs/heads/<branch>",
			},
		}
	case errors.Is(err, repo.ErrThinPack):
		return unpackFailure{
			status: "the pack refers to objects it does not include (a thin pack), which this server does not take",
		}
	case errors.As(err, &client):
		return unpackFailure{status: "the pack did not arrive whole: " + client.Err.Error()}
	case errors.As(err, &bad):
		return unpackFailure{status: "the pack is not a valid Git pack: " + bad.Err.Error()}
	case errors.As(err, &storeErr):
		return unpackFailure{
			status:   "the server could not store the pack; nothing was changed, and the push can be retried",
			internal: true,
		}
	default:
		return unpackFailure{
			status:   "the server failed while taking the pack; nothing was changed, and the push can be retried",
			internal: true,
		}
	}
}

// humanBytes writes a size the way people read it: 300 bytes, 1.5 KiB,
// 256 MiB.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	s := fmt.Sprintf("%.1f", v)
	if v == float64(int64(v)) {
		s = fmt.Sprintf("%d", int64(v))
	}
	return s + " " + []string{"KiB", "MiB", "GiB", "TiB", "PiB"}[exp]
}
