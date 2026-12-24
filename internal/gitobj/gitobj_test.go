package gitobj

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/filemode"

	"github.com/amutable/hetchy/internal/oid"
)

func git(t *testing.T, dir string, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir,
		"GIT_AUTHOR_NAME=A U Thor", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_AUTHOR_DATE=1700000000 +0130",
		"GIT_COMMITTER_NAME=C O Mitter", "GIT_COMMITTER_EMAIL=c@example.com", "GIT_COMMITTER_DATE=1700000100 -0800")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repoWithHistory makes a repository of format f holding a file, an
// executable, a directory, a merge, and an annotated tag, and returns its
// directory.
func repoWithHistory(t *testing.T, f oid.Format) string {
	dir := t.TempDir()
	git(t, dir, "", "init", "-q", "--object-format="+f.String(), "-b", "main")
	os.WriteFile(dir+"/a.txt", []byte("a\n"), 0o644)
	os.Mkdir(dir+"/sub", 0o755)
	os.WriteFile(dir+"/sub/run.sh", []byte("#!/bin/sh\n"), 0o755)
	git(t, dir, "", "add", ".")
	git(t, dir, "", "commit", "-q", "-m", "first\n\nbody")
	git(t, dir, "", "checkout", "-q", "-b", "side")
	os.WriteFile(dir+"/b.txt", []byte("b\n"), 0o644)
	git(t, dir, "", "add", ".")
	git(t, dir, "", "commit", "-q", "-m", "side")
	git(t, dir, "", "checkout", "-q", "main")
	os.WriteFile(dir+"/c.txt", []byte("c\n"), 0o644)
	git(t, dir, "", "add", ".")
	git(t, dir, "", "commit", "-q", "-m", "main")
	git(t, dir, "", "merge", "-q", "--no-ff", "--no-edit", "side")
	git(t, dir, "", "tag", "-a", "-m", "release", "v1")
	return dir
}

func formats() []oid.Format { return []oid.Format{oid.SHA1, oid.SHA256} }

func TestParseGitObjects(t *testing.T) {
	for _, f := range formats() {
		t.Run(f.String(), func(t *testing.T) {
			dir := repoWithHistory(t, f)
			merge := oid.MustParse(f, git(t, dir, "", "rev-parse", "HEAD"))
			c, err := ParseCommit(f, []byte(git(t, dir, "", "cat-file", "commit", merge.String())+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			if want := git(t, dir, "", "rev-parse", "HEAD^{tree}"); c.Tree.String() != want {
				t.Errorf("tree %s, want %s", c.Tree, want)
			}
			if len(c.Parents) != 2 || c.Parents[0].String() != git(t, dir, "", "rev-parse", "HEAD^1") ||
				c.Parents[1].String() != git(t, dir, "", "rev-parse", "HEAD^2") {
				t.Errorf("parents %v", c.Parents)
			}
			if c.Committer.When.Unix() != 1700000100 || c.Committer.Name != "C O Mitter" || c.Committer.Email != "c@example.com" {
				t.Errorf("committer %+v", c.Committer)
			}
			if _, off := c.Committer.When.Zone(); off != -8*3600 {
				t.Errorf("committer zone offset %d", off)
			}

			// The root tree, read as raw bytes (cat-file prints them as is).
			raw := catRaw(t, dir, "tree", c.Tree.String())
			tr, err := ParseTree(f, raw)
			if err != nil {
				t.Fatal(err)
			}
			names := []string{}
			for _, e := range tr.Entries {
				names = append(names, e.Name)
			}
			if strings.Join(names, ",") != "a.txt,b.txt,c.txt,sub" {
				t.Errorf("entries %v", names)
			}
			sub, _ := tr.Entry("sub")
			if sub.Mode != filemode.Dir || sub.ID.String() != git(t, dir, "", "rev-parse", "HEAD:sub") {
				t.Errorf("sub %+v", sub)
			}
			// Encoding what was read gives Git's bytes back.
			if string(tr.Encode()) != string(raw) {
				t.Error("tree re-encoded differs from Git's")
			}
			subRaw := catRaw(t, dir, "tree", sub.ID.String())
			st, err := ParseTree(f, subRaw)
			if err != nil {
				t.Fatal(err)
			}
			if st.Entries[0].Mode != filemode.Executable {
				t.Errorf("run.sh mode %v", st.Entries[0].Mode)
			}

			tag, err := ParseTag(f, catRaw(t, dir, "tag", "v1"))
			if err != nil {
				t.Fatal(err)
			}
			if tag.Target != merge || tag.TargetType != "commit" || tag.Name != "v1" {
				t.Errorf("tag %+v", tag)
			}
		})
	}
}

func catRaw(t *testing.T, dir, typ, rev string) []byte {
	t.Helper()
	cmd := exec.Command("git", "cat-file", typ, rev)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cat-file %s %s: %v", typ, rev, err)
	}
	return out
}

// A commit and tree Hetchy encodes hash to the ids Git gives the same
// content.
func TestEncodeMatchesGit(t *testing.T) {
	for _, f := range formats() {
		t.Run(f.String(), func(t *testing.T) {
			dir := t.TempDir()
			git(t, dir, "", "init", "-q", "--object-format="+f.String())
			blob := oid.Compute(f, "blob", []byte("hello\n"))
			if want := git(t, dir, "hello\n", "hash-object", "--stdin"); blob.String() != want {
				t.Fatalf("blob %s, git %s", blob, want)
			}
			tr := &Tree{Entries: []TreeEntry{
				{Name: "z", Mode: filemode.Regular, ID: blob},
				{Name: "a", Mode: filemode.Executable, ID: blob},
				{Name: "a-dir", Mode: filemode.Dir, ID: oid.Compute(f, "tree", nil)},
			}}
			tr.Sort()
			treeBytes := tr.Encode()
			treeID := oid.Compute(f, "tree", treeBytes)
			if want := git(t, dir, string(treeBytes), "hash-object", "-t", "tree", "--stdin", "--literally"); treeID.String() != want {
				t.Errorf("tree %s, git %s", treeID, want)
			}
			when := time.Unix(1700000000, 0).In(time.FixedZone("", 5*3600+30*60))
			c := &Commit{
				Tree: treeID, Parents: []oid.ID{blob},
				Author:    Signature{"A U Thor", "a@example.com", when},
				Committer: Signature{"C O Mitter", "c@example.com", when},
				Message:   "subject\n\nbody\n",
			}
			enc := c.Encode()
			if want := git(t, dir, string(enc), "hash-object", "-t", "commit", "--stdin", "--literally"); oid.Compute(f, "commit", enc).String() != want {
				t.Errorf("commit id differs from git's")
			}
			back, err := ParseCommit(f, enc)
			if err != nil || back.Tree != treeID || len(back.Parents) != 1 || back.Parents[0] != blob || !back.Committer.When.Equal(when) || back.Message != c.Message {
				t.Errorf("round trip: %+v, %v", back, err)
			}
		})
	}
}

// Ids of the wrong length for the format are refused, not misread.
func TestWrongFormatRefused(t *testing.T) {
	sha1Commit := []byte("tree " + strings.Repeat("a", 40) + "\n\nmsg")
	if _, err := ParseCommit(oid.SHA256, sha1Commit); err == nil {
		t.Error("a SHA-1 commit parsed as SHA-256")
	}
	if _, err := ParseCommit(oid.SHA1, sha1Commit); err != nil {
		t.Error(err)
	}
	// A SHA-1 tree entry is 12 bytes short of a SHA-256 one.
	entry := append([]byte("100644 f\x00"), make([]byte, 20)...)
	if _, err := ParseTree(oid.SHA256, entry); err == nil {
		t.Error("a SHA-1 tree parsed as SHA-256")
	}
	if _, err := ParseCommit(oid.SHA1, []byte("parent "+strings.Repeat("a", 40)+"\n\n")); err == nil {
		t.Error("a commit without a tree parsed")
	}
}
