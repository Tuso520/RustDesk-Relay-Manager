package api

import (
	"net/http"
	"strconv"
	"time"
)

type loginRequest struct {
	Password string `json:"password"`
}

type sessionResponse struct {
	OK        bool      `json:"ok"`
	CSRFToken string    `json:"csrf_token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := decodeJSON(w, r, 4096, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return
	}
	ip := remoteIP(r)
	if ok, wait := s.app.Auth().LoginAllowed(ip); !ok {
		secs := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeError(w, http.StatusTooManyRequests, "too_many_attempts", "too many failed login attempts; try again later")
		return
	}
	if !s.app.Auth().VerifyPassword(req.Password) {
		s.app.Auth().RecordLoginFailure(ip)
		s.log.Warn("auth", "admin login failed", "remote", s.log.AnonymizeIP(ip))
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid credentials")
		return
	}
	s.app.Auth().ResetLoginFailures(ip)
	sess, err := s.app.Auth().CreateSession()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create session")
		return
	}
	s.setSessionCookie(w, r, sess)
	s.log.Info("auth", "admin login succeeded", "remote", s.log.AnonymizeIP(ip))
	writeJSON(w, http.StatusOK, sessionResponse{OK: true, CSRFToken: sess.CSRF, ExpiresAt: sess.Expires})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if sess := sessionFromCtx(r); sess != nil {
		s.app.Auth().Destroy(sess.Token)
	}
	s.clearSessionCookie(w, r)
	s.log.Info("auth", "admin logged out", "remote", s.log.AnonymizeIP(remoteIP(r)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromCtx(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true, "username": "admin",
		"csrf_token": sess.CSRF, "expires_at": sess.Expires,
	})
}

type passwordChangeRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	var req passwordChangeRequest
	if err := decodeJSON(w, r, 4096, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return
	}
	sess, err := s.app.ChangePassword(req.CurrentPassword, req.NewPassword)
	if err != nil {
		code := "invalid_request"
		if err.Error() == "current password is incorrect" {
			code = "invalid_password"
		}
		writeError(w, http.StatusBadRequest, code, err.Error())
		return
	}
	s.setSessionCookie(w, r, sess)
	writeJSON(w, http.StatusOK, sessionResponse{OK: true, CSRFToken: sess.CSRF, ExpiresAt: sess.Expires})
}
