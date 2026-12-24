package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Git runs the git CLI in dir with a private, fixed configuration and
// returns its trimmed output, failing the test on error.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := TryGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// TryGit is Git, returning the error instead of failing.
func TryGit(t testing.TB, dir string, args ...string) (string, error) {
	t.Helper()
	return gitEnv(t, dir, nil, args...)
}

// CommitAt is Commit with author and committer dates set to when.
func CommitAt(t testing.TB, dir, msg string, when time.Time, files map[string]string) string {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	Git(t, dir, "add", "-A")
	date := when.UTC().Format(time.RFC3339)
	if out, err := gitEnv(t, dir, []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date},
		"commit", "-q", "-m", msg); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	return Git(t, dir, "rev-parse", "HEAD")
}

func gitEnv(t testing.TB, dir string, extra []string, args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	home := filepath.Join(os.TempDir(), "hetchy-test-home")
	os.MkdirAll(home, 0o755)
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE=2026-11-19T12:00:00Z", "GIT_COMMITTER_DATE=2026-11-19T12:00:00Z",
		"GIT_TERMINAL_PROMPT=0",
	)
	cmd.Env = append(cmd.Env, extra...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// GitRepo makes a new local repository with branch main and returns its
// directory. It is SHA-256, the object format Hetchy creates repositories
// in by default; GitRepoFormat makes one in either.
func GitRepo(t testing.TB) string {
	t.Helper()
	return GitRepoFormat(t, "sha256")
}

// GitRepoFormat makes a new local repository of object format format
// ("sha1" or "sha256") with branch main and returns its directory.
func GitRepoFormat(t testing.TB, format string) string {
	t.Helper()
	dir := t.TempDir()
	Git(t, dir, "init", "-q", "--object-format="+format, "-b", "main")
	return dir
}

// Commit writes files (name → content) in dir and commits them.
func Commit(t testing.TB, dir, msg string, files map[string]string) string {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	Git(t, dir, "add", "-A")
	Git(t, dir, "commit", "-q", "-m", msg)
	return Git(t, dir, "rev-parse", "HEAD")
}
