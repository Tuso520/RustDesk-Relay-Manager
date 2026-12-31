// Package api implements the versioned local HTTP API of the Relay Manager:
// the scheduling plane consumed by the Rust hbbs hook and the authenticated admin plane
// (REST + embedded web UI).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"path"
	"strings"
	"time"

	"github.com/rustdesk-relay-manager/manager/internal/app"
	"github.com/rustdesk-relay-manager/manager/internal/logging"
	"github.com/rustdesk-relay-manager/manager/internal/version"
)

const (
	sessionCookieName = "rrm_session"
	csrfHeaderName    = "X-CSRF-Token"
	hookTokenHeader   = "X-RRM-Token"
	maxSelectBody     = 4 << 10
	maxAdminBody      = 1 << 20
)

// Server hosts the HTTP API and the embedded web UI.
type Server struct {
	app   *app.App
	log   *logging.Logger
	webFS fs.FS
	mux   *http.ServeMux
	http  *http.Server
}

// New builds the server with all routes registered.
func New(a *app.App, webFS fs.FS) *Server {
	s := &Server{app: a, log: a.Log(), webFS: webFS, mux: http.NewServeMux()}
	s.registerRoutes()
	return s
}

// Handler returns the root handler with security middleware applied.
func (s *Server) Handler() http.Handler {
	return s.withRecover(s.withSecurityHeaders(s.mux))
}

// ListenAndServe starts the HTTP server on addr with hardened timeouts.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	s.http = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	errCh := make(chan error, 1)
	go func() {
		err := s.http.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	select {
	case <-ctx.Done():
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.http.Shutdown(shCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.http == nil {
		return nil
	}
	return s.http.Shutdown(ctx)
}

// Middleware --------------------------------------------------------------------

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += n
	return n, err
}

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("api", "panic while handling request", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				if sw.status == 0 {
					writeError(sw, http.StatusInternalServerError, "internal_error", "internal server error")
				}
			}
			if strings.HasPrefix(r.URL.Path, "/api/") {
				s.log.Debug("api", "http request", "method", r.Method, "path", r.URL.Path, "status", sw.status, "remote", s.log.AnonymizeIP(remoteIP(r)))
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// Response helpers --------------------------------------------------------------

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": apiErrorBody{Code: code, Message: message}})
}

// decodeJSON decodes a size-limited JSON body. Unknown fields are rejected.
func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Reject trailing garbage.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing data")
	}
	return nil
}

// Remote address helpers ----------------------------------------------------------

func remoteAddr(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return ip.Unmap()
}

func remoteIP(r *http.Request) string {
	ip := remoteAddr(r)
	if !ip.IsValid() {
		return ""
	}
	return ip.String()
}

// Static web UI ---------------------------------------------------------------------

var staticTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".svg":  "image/svg+xml",
	".json": "application/json; charset=utf-8",
	".png":  "image/png",
	".ico":  "image/x-icon",
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if p == "" || p == "." {
		p = "index.html"
	}
	if strings.HasPrefix(p, "api/") {
		writeError(w, http.StatusNotFound, "not_found", "unknown API endpoint")
		return
	}
	if s.webFS == nil {
		writeError(w, http.StatusNotFound, "not_found", "web UI not embedded")
		return
	}
	data, err := fs.ReadFile(s.webFS, p)
	if err != nil {
		// Single-page app fallback: unknown non-file paths get index.html.
		if !strings.Contains(path.Base(p), ".") {
			data, err = fs.ReadFile(s.webFS, "index.html")
			p = "index.html"
		}
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
	}
	ext := strings.ToLower(path.Ext(p))
	ct := staticTypes[ext]
	if ct == "" {
		ct = mime.TypeByExtension(ext)
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// Version helper used by health endpoints.

func apiVersion() string { return version.APIVersion }
