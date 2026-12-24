// Package hetchy is Hetchy's entry point for Google Cloud Run functions:
// deploy this directory with --function Hetchy. The standalone server for
// other clouds and on-prem is cmd/hetchy. Both read the same environment
// variables (internal/config).
package hetchy

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"sync"

	"github.com/GoogleCloudPlatform/functions-framework-go/functions"

	"github.com/amutable/hetchy/internal/config"
)

func init() {
	functions.HTTP("Hetchy", serve)
}

var (
	once    sync.Once
	handler http.Handler
	initErr error
)

// serve builds the handler on the first request (so a misconfiguration is
// reported, not a crash loop) and serves every request with it.
func serve(w http.ResponseWriter, r *http.Request) {
	once.Do(func() {
		log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
		s, err := config.Store(context.Background())
		if err != nil {
			initErr = err
			log.Error("configuring the store; every request will fail until the configuration is fixed", "err", err)
			return
		}
		handler, initErr = config.Handler(context.Background(), s, log)
		if initErr != nil {
			log.Error("configuring the server; every request will fail until the configuration is fixed", "err", initErr)
		}
	})
	if initErr != nil {
		// The detail is for the operator, in the log: it reaches clients
		// before they are authenticated.
		http.Error(w, "hetchy: the server is misconfigured and cannot serve requests; its operator can see why in the server's log",
			http.StatusInternalServerError)
		return
	}
	handler.ServeHTTP(w, r)
}
