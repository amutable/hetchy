// Package config builds Hetchy's server from environment variables, the same
// way for the standalone binary and the Cloud Run function.
package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"google.golang.org/api/option"

	apispec "github.com/amutable/hetchy/api"
	"github.com/amutable/hetchy/internal/api"
	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/githttp"
	"github.com/amutable/hetchy/internal/oid"
	"github.com/amutable/hetchy/internal/repo"
	"github.com/amutable/hetchy/internal/store"
	"github.com/amutable/hetchy/internal/store/dirstore"
	"github.com/amutable/hetchy/internal/store/gcsstore"
	"github.com/amutable/hetchy/internal/store/memstore"
	"github.com/amutable/hetchy/internal/store/s3store"
)

// Version is the build serving, which /health reports (set by main).
var Version = "dev"

// Variables:
//
//	HETCHY_STORE          gcs, s3, or memory (memory loses everything on exit)
//	HETCHY_BUCKET         the bucket (gcs and s3)
//	S3_ENDPOINT           an S3-compatible service; empty for AWS S3
//	GCS_ENDPOINT          a GCS-compatible service's JSON API; empty for Google's
//	GCS_TOKEN_FILE        its bearer token, in a file read again whenever it changes
//	GCS_TOKEN             or the token itself
//	AWS_REGION            the S3 region (credentials: the AWS SDK's usual chain)
//	GOMEMLIMIT            the memory budget: the memory figures below default to shares of it
//	HETCHY_CACHE_MAX_BYTES  memory for cached pack indexes and blocks (1/4 of the budget; 1 GiB without one)
//	HETCHY_MAX_API_BODY   largest commit API request (default 32 MiB)
//	HETCHY_MAX_OBJECT_BYTES  largest object a push may hold (1/8 of the budget; 256 MiB without one)
//	HETCHY_SPILL_BYTES    memory indexing a push holds before spilling to the store (1/16; 64 MiB)
//	HETCHY_NON_FAST_FORWARD  force pushes to branches: confirm (default: refused until pushed again within a minute), accept, or refuse
//	HETCHY_DEFAULT_OBJECT_FORMAT  object format of repositories the API creates without one named: sha256 (default) or sha1 (a push uses the pusher's)
//	HETCHY_AUTH           google, or none (required: no default)
//	HETCHY_AUTH_AUDIENCES token audiences accepted (google; comma-separated)
//	HETCHY_AUTH_DOMAINS   Google Workspace domains admitted (google)
//	HETCHY_AUTH_EMAILS    accounts admitted, e.g. service accounts (google)
//
// GCS uses Application Default Credentials, or STORAGE_EMULATOR_HOST.

// RecoveryStore opens the configured store for the commands that check,
// rebuild and export repositories, which also take a copy of a bucket in a
// local directory: HETCHY_STORE=dir, with HETCHY_BUCKET its path.
func RecoveryStore(ctx context.Context) (store.Store, error) {
	if os.Getenv("HETCHY_STORE") == "dir" {
		return dirstore.New(os.Getenv("HETCHY_BUCKET"))
	}
	return Store(ctx)
}

// Store opens the configured store.
func Store(ctx context.Context) (store.Store, error) {
	bucket := os.Getenv("HETCHY_BUCKET")
	switch kind := os.Getenv("HETCHY_STORE"); kind {
	case "gcs":
		endpoint, token, file := os.Getenv("GCS_ENDPOINT"), os.Getenv("GCS_TOKEN"), os.Getenv("GCS_TOKEN_FILE")
		if endpoint == "" {
			if token != "" || file != "" {
				return nil, errors.New("GCS_TOKEN and GCS_TOKEN_FILE are for a GCS_ENDPOINT, which is not set (Google's GCS uses Application Default Credentials)")
			}
			return gcsstore.New(ctx, bucket)
		}
		if token != "" && file != "" {
			return nil, errors.New("set GCS_TOKEN or GCS_TOKEN_FILE, not both")
		}
		return gcsstore.New(ctx, bucket, gcsstore.Endpoint(endpoint, token, file)...)
	case "s3":
		return s3store.New(ctx, s3store.Config{
			Bucket:   bucket,
			Endpoint: os.Getenv("S3_ENDPOINT"),
			Region:   os.Getenv("AWS_REGION"),
		})
	case "memory":
		return memstore.New(), nil
	case "dir":
		return nil, errors.New("HETCHY_STORE=dir is for hetchy check, rebuild and export, on a copy of a bucket: a directory cannot be served, as two servers on it would undo each other's changes")
	case "":
		return nil, fmt.Errorf("HETCHY_STORE is not set (gcs, s3, or memory)")
	default:
		return nil, fmt.Errorf("HETCHY_STORE=%q: want gcs, s3, or memory", kind)
	}
}

// bytesVar reads a positive byte count from the environment.
func bytesVar(name string, def int64) (int64, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive number of bytes", name, v)
	}
	return n, nil
}

// Repos builds the repository set on s. Its memory budget is the Go
// runtime's memory limit (GOMEMLIMIT), if one is set: each memory figure
// not configured is a share of it (repo.Repos.Sizes).
func Repos(s store.Store) (*repo.Repos, error) {
	r := &repo.Repos{Store: s}
	if limit := debug.SetMemoryLimit(-1); limit < math.MaxInt64 {
		r.MemoryBytes = limit
	}
	var err error
	if r.CacheMaxBytes, err = bytesVar("HETCHY_CACHE_MAX_BYTES", 0); err != nil {
		return nil, err
	}
	if r.MaxObjectBytes, err = bytesVar("HETCHY_MAX_OBJECT_BYTES", 0); err != nil {
		return nil, err
	}
	spill, err := bytesVar("HETCHY_SPILL_BYTES", 0)
	if err != nil {
		return nil, err
	}
	r.SpillBytes = int(min(spill, 1<<40))
	if v := os.Getenv("HETCHY_DEFAULT_OBJECT_FORMAT"); v != "" {
		f, err := oid.ParseFormat(v)
		if err != nil {
			return nil, fmt.Errorf("HETCHY_DEFAULT_OBJECT_FORMAT=%q: want sha256 or sha1", v)
		}
		r.DefaultObjectFormat = f
	}
	return r, nil
}

// nonFastForward reads HETCHY_NON_FAST_FORWARD: what becomes of a push that
// rewrites a branch.
func nonFastForward() (repo.NonFastForwardPolicy, error) {
	switch v := os.Getenv("HETCHY_NON_FAST_FORWARD"); v {
	case "", "confirm":
		return repo.ConfirmNonFastForward, nil
	case "accept":
		return repo.AcceptNonFastForward, nil
	case "refuse":
		return repo.RefuseNonFastForward, nil
	default:
		return 0, fmt.Errorf("HETCHY_NON_FAST_FORWARD=%q: want confirm (the default), accept, or refuse", v)
	}
}

// logSizes tells the operator the memory figures in force, and where
// they come from.
func logSizes(log *slog.Logger, r *repo.Repos) {
	sz := r.Sizes()
	mib := func(n int64) string { return fmt.Sprintf("%d MiB", n>>20) }
	from := "the fixed defaults: set GOMEMLIMIT to the instance's memory to size them to it"
	if r.MemoryBytes > 0 {
		from = "shares of GOMEMLIMIT, " + mib(r.MemoryBytes) + ", where not set"
	}
	log.Info("memory sizes, from "+from,
		"cache", mib(sz.Cache), "chunk", mib(sz.Chunk), "max_object", mib(sz.MaxObject),
		"spill", mib(sz.Spill), "delta_bases", mib(sz.Bases), "decoded", mib(sz.Decoded))
}

// list reads a comma-separated list from the environment.
func list(name string) []string {
	var out []string
	for _, s := range strings.Split(os.Getenv(name), ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Auth builds the authentication middleware HETCHY_AUTH selects, or nil for
// "none". It must be set: a server that forgot to configure authentication
// refuses to start rather than serve everyone. opts configure the client
// that fetches Google's keys (tests substitute their own).
func Auth(ctx context.Context, log *slog.Logger, opts ...option.ClientOption) (*auth.Middleware, error) {
	switch mode := os.Getenv("HETCHY_AUTH"); mode {
	case "none":
		log.Warn("HETCHY_AUTH=none: every request is allowed, without credentials")
		return nil, nil
	case "google":
		audiences := list("HETCHY_AUTH_AUDIENCES")
		if len(audiences) == 0 {
			return nil, errors.New("HETCHY_AUTH=google needs HETCHY_AUTH_AUDIENCES (e.g. " +
				auth.GcloudClientID + " for users' gcloud tokens, and the service URL for service accounts)")
		}
		policy := &auth.Policy{Domains: list("HETCHY_AUTH_DOMAINS"), Emails: list("HETCHY_AUTH_EMAILS")}
		if len(policy.Domains) == 0 && len(policy.Emails) == 0 {
			return nil, errors.New("HETCHY_AUTH=google needs HETCHY_AUTH_DOMAINS or HETCHY_AUTH_EMAILS")
		}
		v, err := auth.NewGoogle(ctx, audiences, opts...)
		if err != nil {
			return nil, err
		}
		return &auth.Middleware{Verifier: v, Policy: policy, Exempt: []string{"/health"}, Log: log}, nil
	case "":
		return nil, errors.New("HETCHY_AUTH is not set (google, or none to allow everyone)")
	default:
		return nil, fmt.Errorf("HETCHY_AUTH=%q: want google or none", mode)
	}
}

// ReportRetention logs whether the bucket keeps deleted and overwritten
// objects (GCS soft delete, S3 versioning), which garbage collection and
// every manifest update leave behind as billed storage. It never fails: a
// store that cannot tell, or a role that may not read bucket settings, gets
// a note instead.
func ReportRetention(ctx context.Context, s store.Store, log *slog.Logger) {
	rr, ok := s.(store.RetentionReporter)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := rr.Retention(ctx)
	switch {
	case err != nil:
		log.Info("could not read the bucket's retention settings (soft delete or versioning); "+
			"grant read access to bucket settings to see them (GCS: roles/storage.legacyBucketReader, "+
			"S3: s3:GetBucketVersioning)", "err", err)
	case r.Enabled && r.Duration > 0:
		log.Info("bucket "+r.Kind+" is on: deleted and replaced objects (collected packs, old manifests) "+
			"are kept, and billed, for "+r.Duration.String()+"; see docs/DEPLOY.md", "retention", r.Duration.String())
	case r.Enabled:
		log.Info("bucket " + r.Kind + " is on: deleted and replaced objects (collected packs, old manifests) " +
			"are kept, and billed, until a lifecycle rule removes them; see docs/DEPLOY.md")
	default:
		log.Info("bucket " + r.Kind + " is off: deleted objects are gone at once")
	}
}

// Handler builds the server's HTTP handler on s, behind the configured
// authentication.
func Handler(ctx context.Context, s store.Store, log *slog.Logger, opts ...option.ClientOption) (http.Handler, error) {
	ReportRetention(ctx, s, log)
	authn, err := Auth(ctx, log, opts...)
	if err != nil {
		return nil, err
	}
	nonFF, err := nonFastForward()
	if err != nil {
		return nil, err
	}
	// For measurement only: a local store made as slow as a real one.
	if v := os.Getenv("HETCHY_STORE_LATENCY"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("HETCHY_STORE_LATENCY=%q: want a duration, e.g. 30ms", v)
		}
		s = &store.Slow{Store: s, Latency: d, WriteLatency: 2 * d, BytesPerSecond: 100e6}
		log.Warn("HETCHY_STORE_LATENCY: every store call is delayed, for measurement", "latency", d.String(),
			"write_latency", (2 * d).String(), "bytes_per_second", 100e6)
	}
	// Requests use the store through a meter, so the access log can say
	// what each cost (ReportRetention, above, needs the store itself).
	repos, err := Repos(&store.Metered{Store: s})
	if err != nil {
		return nil, err
	}
	logSizes(log, repos)
	mux := http.NewServeMux()
	// Not /healthz: Cloud Run's front end reserves it, answering 404 itself.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\nversion " + Version + "\n"))
	})
	maxBody, err := bytesVar("HETCHY_MAX_API_BODY", api.DefaultMaxBody)
	if err != nil {
		return nil, err
	}
	mux.Handle("/api/", &api.Handler{Repos: repos, Log: log, MaxBody: maxBody})
	mux.HandleFunc("GET /api/v1/openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(apispec.OpenAPI)
	})
	mux.Handle("/", &githttp.Handler{Repos: repos, NonFastForward: nonFF, Log: log})
	logged := accessLog(log, mux)
	if authn == nil {
		return logged, nil
	}
	return authn.Wrap(logged), nil
}
