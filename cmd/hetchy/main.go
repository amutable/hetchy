// Command hetchy serves Git repositories kept in GCS or S3. See
// internal/config for its environment variables.
//
//	hetchy              serve on $PORT
//	hetchy gc [repo…]   collect garbage in the named repositories, or all
//
// and, for recovery, with no server needed, on the bucket or a copy of it in
// a local directory:
//
//	hetchy check [repo…]      check what is stored, changing nothing
//	hetchy rebuild [repo…]    check, and repair what the packs' data can
//	hetchy export repo dir    write a repository out as a bare Git repository
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/amutable/hetchy/internal/config"
	"github.com/amutable/hetchy/internal/manifest"
	"github.com/amutable/hetchy/internal/repo"
)

var version = "dev"

func main() {
	// Every line carries the build, so what a log or a benchmark measured
	// is known from the record itself, not from who deployed what when.
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("version", version)
	if rev := os.Getenv("K_REVISION"); rev != "" { // Cloud Run's revision: its settings
		log = log.With("revision", rev)
	}
	config.Version = version
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch {
	case len(os.Args) > 1 && os.Args[1] == "gc":
		err = gc(ctx, os.Args[2:])
	case len(os.Args) > 1 && (os.Args[1] == "check" || os.Args[1] == "rebuild"):
		err = check(ctx, os.Args[1] == "rebuild", os.Args[2:])
	case len(os.Args) == 4 && os.Args[1] == "export":
		err = export(ctx, os.Args[2], os.Args[3])
	case len(os.Args) > 1:
		err = fmt.Errorf("cannot run %q (usage: hetchy [gc [repo…] | check [repo…] | rebuild [repo…] | export repo dir])", strings.Join(os.Args[1:], " "))
	default:
		err = serve(ctx, log)
	}
	if err != nil {
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, log *slog.Logger) error {
	s, err := config.Store(ctx)
	if err != nil {
		return err
	}
	h, err := config.Handler(ctx, s, log)
	if err != nil {
		return err
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	// Serve HTTP/1 and unencrypted HTTP/2 (h2c). Behind Cloud Run with
	// --use-http2, h2c lifts the 32 MiB limit on HTTP/1 request bodies, so
	// large pushes work.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
		Protocols:         &protocols,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	// HETCHY_DEBUG_ADDR, if set, serves Go's profiles (net/http/pprof) on
	// that address alone, never on the public port: for measuring where
	// memory and time go. Bind it to localhost.
	if addr := os.Getenv("HETCHY_DEBUG_ADDR"); addr != "" {
		dbg := http.NewServeMux()
		dbg.HandleFunc("/debug/pprof/", pprof.Index)
		dbg.HandleFunc("/debug/pprof/profile", pprof.Profile)
		go func() {
			log.Warn("serving Go's profiles", "addr", addr)
			if err := http.ListenAndServe(addr, dbg); err != nil {
				log.Error("debug listener", "err", err)
			}
		}()
	}
	logResources(log)
	log.Info("listening", "addr", srv.Addr, "store", os.Getenv("HETCHY_STORE"))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// logResources logs, once, what the instance has to work with: the CPUs Go
// sees and uses, the container's memory limit (cgroup v2's memory.max; 0
// when none is set or it cannot be read), and the memory limit Go keeps
// the heap under. With the version and revision on every line, a log or a
// benchmark says what served it, not only what it measured.
func logResources(log *slog.Logger) {
	var container int64
	if b, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		container, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64) // "max": 0
	}
	mib := func(n int64) int64 { return n >> 20 }
	log.Info("resources",
		"cpus", runtime.NumCPU(), "gomaxprocs", runtime.GOMAXPROCS(0),
		"container_memory_mib", mib(container),
		"gomemlimit_mib", mib(debug.SetMemoryLimit(-1)))
}

// gc collects garbage and prints one JSON report per repository.
func gc(ctx context.Context, names []string) error {
	s, err := config.Store(ctx)
	if err != nil {
		return err
	}
	repos, err := config.Repos(s)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		if names, err = repos.List(ctx); err != nil {
			return err
		}
	}
	enc := json.NewEncoder(os.Stdout)
	var errs []error // one repository's failure is no reason to leave the rest
	for _, n := range names {
		rep, err := repos.GC(ctx, n)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
			continue
		}
		enc.Encode(rep)
	}
	return errors.Join(errs...)
}

// check checks repositories as stored, and with rebuild repairs what it can,
// printing one JSON report for each. It fails if any is left with a problem.
func check(ctx context.Context, rebuild bool, names []string) error {
	repos, err := recovery(ctx)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		if names, err = repos.List(ctx); err != nil {
			return err
		}
	}
	run := repos.Check
	if rebuild {
		run = repos.Rebuild
	}
	enc := json.NewEncoder(os.Stdout)
	var errs []error
	for _, n := range names {
		rep, err := run(ctx, n)
		switch {
		case errors.Is(err, repo.ErrNotFound):
			// Listed for a pack or chunk with no manifest: a first push that
			// never finished, for garbage collection; or a lost manifest.
			errs = append(errs, fmt.Errorf("%w: there is no %s", err, manifest.Key(n)))
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
		default:
			enc.Encode(rep)
			if !rep.OK {
				errs = append(errs, fmt.Errorf("%s has problems", n))
			}
		}
	}
	return errors.Join(errs...)
}

// export writes a repository out as a bare Git repository.
func export(ctx context.Context, name, dir string) error {
	repos, err := recovery(ctx)
	if err != nil {
		return err
	}
	rep, err := repos.Export(ctx, name, dir)
	if err != nil {
		return err
	}
	json.NewEncoder(os.Stdout).Encode(rep)
	if !rep.OK {
		return fmt.Errorf("%s was exported with problems", name)
	}
	return nil
}

func recovery(ctx context.Context) (*repo.Repos, error) {
	s, err := config.RecoveryStore(ctx)
	if err != nil {
		return nil, err
	}
	return config.Repos(s)
}
