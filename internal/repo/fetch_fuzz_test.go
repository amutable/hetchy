package repo

import "testing"

func FuzzParseFilter(f *testing.F) {
	for _, s := range []string{"blob:none", "blob:limit=1k", "blob:limit=10m", "tree:0", "tree:3", "sparse:oid=x", "blob:limit=-1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, spec string) {
		flt, err := ParseFilter(spec)
		if err != nil {
			return
		}
		if flt.BlobLimit < 0 || flt.TreeDepth < 0 {
			t.Fatalf("ParseFilter(%q) = %+v", spec, flt)
		}
	})
}
