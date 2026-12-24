package githttp

import (
	"bytes"
	"testing"

	"github.com/amutable/hetchy/internal/pktline"
)

func pkts(lines ...string) []byte {
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	for _, l := range lines {
		switch l {
		case "":
			w.Flush()
		case "|":
			w.Delim()
		default:
			w.Data([]byte(l))
		}
	}
	return b.Bytes()
}

func FuzzReadCommands(f *testing.F) {
	z := "0000000000000000000000000000000000000000"
	h := "1111111111111111111111111111111111111111"
	f.Add(pkts(z+" "+h+" refs/heads/main\x00report-status side-band-64k atomic\n", ""))
	f.Add(pkts(h+" "+z+" refs/heads/x\n", ""))
	f.Add(pkts("shallow "+h+"\n", ""))
	receive, _ := recordTraffic(f)
	if len(receive) == 0 {
		f.Fatal("recorded no receive-pack requests")
	}
	for _, b := range receive {
		if _, err := readCommands(pktline.NewReader(bytes.NewReader(b))); err != nil {
			f.Fatalf("git's own push request did not parse: %v\n%q", err, b)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		req, err := readCommands(pktline.NewReader(bytes.NewReader(in)))
		if err != nil {
			return
		}
		for _, c := range req.cmds {
			if n := len(c.Old.String()); c.Ref == "" || n != 40 && n != 64 || c.Old.Format() != c.New.Format() {
				t.Fatalf("accepted command %+v", c)
			}
		}
	})
}

func FuzzReadV2(f *testing.F) {
	f.Add(pkts("command=ls-refs\n", "agent=git/2\n", "|", "peel\n", "symrefs\n", "ref-prefix refs/heads/\n", ""))
	f.Add(pkts("command=fetch\n", "|", "want 1111111111111111111111111111111111111111\n", "done\n", ""))
	_, upload := recordTraffic(f)
	if len(upload) == 0 {
		f.Fatal("recorded no upload-pack requests")
	}
	for _, b := range upload {
		if _, err := readV2(pktline.NewReader(bytes.NewReader(b))); err != nil {
			f.Fatalf("git's own fetch request did not parse: %v\n%q", err, b)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		req, err := readV2(pktline.NewReader(bytes.NewReader(in)))
		if err == nil && req.command == "" {
			t.Fatal("accepted a request without a command")
		}
	})
}
