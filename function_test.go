package hetchy

import (
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/functions-framework-go/funcframework"

	"github.com/amutable/hetchy/internal/testenv"
)

// The function, served by the Functions Framework as Cloud Run serves it
// (FUNCTION_TARGET=Hetchy), takes a push, a clone and an API call, with
// configuration from the environment.
func TestFunctionSmoke(t *testing.T) {
	t.Setenv("HETCHY_STORE", "memory")
	t.Setenv("HETCHY_AUTH", "none")
	t.Setenv("FUNCTION_TARGET", "Hetchy")

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	errc := make(chan error, 1)
	// The framework's server cannot be stopped; it ends with the test binary.
	go func() { errc <- funcframework.StartHostPort("127.0.0.1", port) }()
	base := "http://127.0.0.1:" + port
	for deadline := time.Now().Add(10 * time.Second); ; {
		select {
		case err := <-errc:
			t.Fatalf("functions framework: %v", err)
		default:
		}
		if resp, err := http.Get(base + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("health: %s", resp.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the functions framework did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	src := testenv.GitRepo(t)
	head := testenv.Commit(t, src, "first", map[string]string{"README": "hi\n"})
	testenv.Git(t, src, "push", "-q", base+"/smoke.git", "main")
	dst := filepath.Join(t.TempDir(), "clone")
	testenv.Git(t, "", "clone", "-q", base+"/smoke.git", dst)
	if got := testenv.Git(t, dst, "rev-parse", "HEAD"); got != head {
		t.Fatalf("cloned %s, pushed %s", got, head)
	}
	resp, err := http.Get(base + "/api/v1/repos/smoke/resolve?rev=main")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("API: %v %v", resp, err)
	}
	resp.Body.Close()
}
