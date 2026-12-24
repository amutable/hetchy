package githttp

import (
	"context"
	"strings"
	"testing"

	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store/memstore"
)

func FuzzParseFetch(f *testing.F) {
	h := "1111111111111111111111111111111111111111"
	f.Add("want " + h + "\ndeepen 3\ndeepen-relative\nfilter blob:none\ninclude-tag\ndone")
	f.Add("shallow " + h + "\ndeepen-since 1700000000\ndeepen-not main")
	f.Add("deepen -1\nfilter sparse:oid=x")
	repos := &repo.Repos{Store: memstore.New()}
	snap, err := repos.Open(context.Background(), "r")
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { snap.Close() })
	f.Fuzz(func(t *testing.T, args string) {
		req, _, err := parseFetch(snap, strings.Split(args, "\n"))
		if err != nil {
			return
		}
		if req.Depth < 0 || (req.Relative && req.Depth == 0) {
			t.Fatalf("accepted %+v", req)
		}
	})
}
