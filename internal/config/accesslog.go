package config

import (
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/amutable/hetchy/internal/auth"
	"github.com/amutable/hetchy/internal/store"
)

// accessLog logs each request once it is answered: method, path, status,
// bytes received and sent, duration, the caller's account, and what the
// request cost in the store (operations by billing class, bytes each way;
// counted through a store.Metered). Health checks are logged at Debug. It
// runs inside authentication, so refused requests are logged there, with
// why.
func accessLog(log *slog.Logger, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		in := &bodyCounter{ReadCloser: r.Body}
		r.Body = in
		var m store.Meter
		r = r.WithContext(store.WithMeter(r.Context(), &m))
		h.ServeHTTP(rec, r)
		attrs := []any{
			"method", r.Method, "path", r.URL.Path, "status", rec.status,
			"bytes_in", in.n, "bytes_out", rec.bytes, "duration_ms", time.Since(start).Milliseconds(),
			"store_reads", m.Reads.Load(), "store_writes", m.Writes.Load(), "store_lists", m.Lists.Load(),
			"store_deletes", m.Deletes.Load(), "store_bytes_read", m.BytesRead.Load(),
			"store_bytes_written", m.BytesWritten.Load(),
			"store_read_ms", time.Duration(m.ReadWait.Load()).Milliseconds(),
			"store_read_max_ms", time.Duration(m.ReadWaitMax.Load()).Milliseconds(),
			"store_reads_slow", m.SlowReads.Load(),
			"store_stats", m.Stats.Load(),
			"store_stat_ms", time.Duration(m.StatWait.Load()).Milliseconds(),
		}
		if id, ok := auth.FromContext(r.Context()); ok {
			attrs = append(attrs, "email", id.Email)
		}
		level := slog.LevelInfo
		switch {
		case r.URL.Path == "/health":
			level = slog.LevelDebug
		case rec.status >= 500:
			level = slog.LevelWarn
		}
		log.Log(r.Context(), level, "request", attrs...)
	})
}

// bodyCounter counts the request body read.
type bodyCounter struct {
	io.ReadCloser
	n int64
}

func (b *bodyCounter) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n += int64(n)
	return n, err
}

// recorder notes the status and size of a response. It passes Flush on,
// which Git's side-band streaming needs.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
}

func (r *recorder) WriteHeader(status int) {
	if !r.wrote {
		r.status, r.wrote = status, true
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	r.wrote = true
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
