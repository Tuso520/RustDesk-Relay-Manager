package api

import (
	"context"
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rustdesk-relay-manager/manager/internal/auth"
)

type ctxKey int

const ctxKeySession ctxKey = iota

func (s *Server) registerRoutes() {
	m := s.mux
	m.HandleFunc("GET /healthz", s.handleHealthz)
	m.HandleFunc("GET /readyz", s.handleReadyz)

	// Authentication.
	m.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	m.HandleFunc("POST /api/v1/auth/logout", s.adminGuard(true, s.handleLogout))
	m.HandleFunc("GET /api/v1/auth/me", s.adminGuard(false, s.handleMe))
	m.HandleFunc("POST /api/v1/auth/password", s.adminGuard(true, s.handlePassword))

	// Scheduling plane (hook).
	m.HandleFunc("POST /api/v1/relay/select", s.hookGuard(s.handleSelect))
	for _, method := range []string{"GET", "HEAD", "PUT", "PATCH", "DELETE", "OPTIONS"} {
		m.HandleFunc(method+" /api/v1/relay/select", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", "POST")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST /api/v1/relay/select")
		})
	}

	// Admin plane.
	m.HandleFunc("GET /api/v1/status", s.adminGuard(false, s.handleStatus))
	m.HandleFunc("GET /api/v1/nodes", s.adminGuard(false, s.handleNodesList))
	m.HandleFunc("POST /api/v1/nodes", s.adminGuard(true, s.handleNodeCreate))
	m.HandleFunc("GET /api/v1/nodes/export", s.adminGuard(false, s.handleConfigExport))
	m.HandleFunc("POST /api/v1/nodes/import", s.adminGuard(true, s.handleConfigImport))
	m.HandleFunc("PUT /api/v1/nodes/{id}", s.adminGuard(true, s.handleNodeUpdate))
	m.HandleFunc("DELETE /api/v1/nodes/{id}", s.adminGuard(true, s.handleNodeDelete))
	m.HandleFunc("POST /api/v1/nodes/{id}/check", s.adminGuard(true, s.handleNodeCheck))
	m.HandleFunc("GET /api/v1/config", s.adminGuard(false, s.handleConfigGet))
	m.HandleFunc("PUT /api/v1/config", s.adminGuard(true, s.handleConfigPut))
	m.HandleFunc("GET /api/v1/config/export", s.adminGuard(false, s.handleConfigExport))
	m.HandleFunc("POST /api/v1/config/import", s.adminGuard(true, s.handleConfigImport))
	m.HandleFunc("POST /api/v1/scheduler/test", s.adminGuard(true, s.handleSchedulerTest))
	m.HandleFunc("GET /api/v1/logs", s.adminGuard(false, s.handleLogs))
	m.HandleFunc("GET /api/v1/version", s.adminGuard(false, s.handleVersion))
	m.HandleFunc("GET /api/v1/geoip", s.adminGuard(false, s.handleGeoIPStatus))
	m.HandleFunc("POST /api/v1/geoip/update", s.adminGuard(true, s.handleGeoIPUpdate))

	// Embedded web UI + JSON 404 fallback.
	m.HandleFunc("GET /", s.handleStatic)
	m.HandleFunc("/", s.handleStatic)
}

func (s *Server) sessionFromRequest(r *http.Request) *auth.Session {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	sess, ok := s.app.Auth().Validate(c.Value)
	if !ok {
		return nil
	}
	return sess
}

func sessionFromCtx(r *http.Request) *auth.Session {
	sess, _ := r.Context().Value(ctxKeySession).(*auth.Session)
	return sess
}

func (s *Server) sourceAllowed(r *http.Request) bool {
	ip := remoteAddr(r)
	if !ip.IsValid() {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	for _, p := range s.app.AllowedSources() {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// hookGuard restricts the scheduling API to loopback / configured sources and validates
// the optional shared hook token.
func (s *Server) hookGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.app.StatsRaw().RecordAPIRequest()
		if !s.sourceAllowed(r) {
			writeError(w, http.StatusForbidden, "forbidden_source", "scheduling API is restricted to local or explicitly allowed sources")
			return
		}
		if tok := s.app.HookToken(); tok != "" {
			given := r.Header.Get(hookTokenHeader)
			if given == "" {
				if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
					given = strings.TrimPrefix(a, "Bearer ")
				}
			}
			if subtle.ConstantTimeCompare([]byte(given), []byte(tok)) != 1 {
				writeError(w, http.StatusUnauthorized, "invalid_token", "missing or invalid hook token")
				return
			}
		}
		next(w, r)
	}
}

// adminGuard requires an authenticated session; mutating requests additionally require
// the per-session CSRF token and a same-origin Origin header when present.
func (s *Server) adminGuard(mutating bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.app.StatsRaw().RecordAPIRequest()
		sess := s.sessionFromRequest(r)
		if sess == nil {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "admin login required")
			return
		}
		if mutating {
			given := r.Header.Get(csrfHeaderName)
			if subtle.ConstantTimeCompare([]byte(given), []byte(sess.CSRF)) != 1 {
				writeError(w, http.StatusForbidden, "invalid_csrf", "missing or invalid CSRF token")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeError(w, http.StatusForbidden, "invalid_origin", "cross-origin request rejected")
					return
				}
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKeySession, sess)))
	}
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ttl := time.Until(sess.Expires)
	if ttl < 0 {
		ttl = 0
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: sess.Token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r),
		MaxAge: int(ttl.Seconds()), Expires: sess.Expires,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r),
		MaxAge: -1, Expires: time.Unix(0, 0),
	})
}
