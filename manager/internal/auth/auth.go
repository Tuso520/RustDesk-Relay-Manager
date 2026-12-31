// Package auth implements admin password verification (bcrypt), in-memory sessions with
// CSRF tokens, and per-IP login rate limiting. No fixed default password exists.
package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	// MinPasswordLength is the minimum admin password length.
	MinPasswordLength = 10
	// MaxPasswordLength bounds bcrypt input size.
	MaxPasswordLength = 128
	bcryptCost        = 11

	loginMaxFailures  = 5
	loginWindow       = 5 * time.Minute
	loginLockDuration = 5 * time.Minute
	maxSessions       = 256
	maxAttemptKeys    = 1024
)

// Session is an authenticated admin session.
type Session struct {
	Token   string
	CSRF    string
	Created time.Time
	Expires time.Time
}

type attempt struct {
	failures    int
	first       time.Time
	lockedUntil time.Time
}

// Manager owns credentials and sessions.
type Manager struct {
	mu       sync.Mutex
	hash     string
	ttl      time.Duration
	sessions map[string]*Session
	attempts map[string]*attempt
	now      func() time.Time
}

// New creates an auth manager. passwordHash may be empty (bootstrap pending).
func New(passwordHash string, ttl time.Duration) *Manager {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	return &Manager{
		hash: passwordHash, ttl: ttl,
		sessions: map[string]*Session{}, attempts: map[string]*attempt{},
		now: time.Now,
	}
}

// ValidatePasswordPolicy checks password strength requirements.
func ValidatePasswordPolicy(pw string) error {
	if len(pw) < MinPasswordLength {
		return fmt.Errorf("password must be at least %d characters", MinPasswordLength)
	}
	if len(pw) > MaxPasswordLength {
		return fmt.Errorf("password must be at most %d characters", MaxPasswordLength)
	}
	return nil
}

// HashPassword validates the password policy and returns its bcrypt hash.
func HashPassword(pw string) (string, error) {
	if err := ValidatePasswordPolicy(pw); err != nil {
		return "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

// CheckPassword compares a bcrypt hash with a plaintext password.
func CheckPassword(hash, pw string) bool {
	if hash == "" || pw == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// GeneratePassword returns a random password from a non-ambiguous alphabet.
func GeneratePassword(n int) (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	if n < MinPasswordLength {
		n = 20
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, n)
	for i, b := range buf {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out), nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// HasPassword reports whether an admin password hash is configured.
func (m *Manager) HasPassword() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hash != ""
}

// VerifyPassword checks a login attempt against the stored hash.
func (m *Manager) VerifyPassword(pw string) bool {
	m.mu.Lock()
	hash := m.hash
	m.mu.Unlock()
	return CheckPassword(hash, pw)
}

// SetPasswordHash installs a new hash and invalidates all sessions.
func (m *Manager) SetPasswordHash(hash string) {
	m.mu.Lock()
	m.hash = hash
	m.sessions = map[string]*Session{}
	m.mu.Unlock()
}

// SetTTL updates the session lifetime for new sessions.
func (m *Manager) SetTTL(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	m.mu.Lock()
	m.ttl = ttl
	m.mu.Unlock()
}

// TTL returns the session lifetime.
func (m *Manager) TTL() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ttl
}

// LoginAllowed reports whether the IP may attempt a login. When locked it returns the
// remaining lock duration.
func (m *Manager) LoginAllowed(ip string) (bool, time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempts[ip]
	if !ok {
		return true, 0
	}
	now := m.now()
	if now.Before(a.lockedUntil) {
		return false, a.lockedUntil.Sub(now)
	}
	if a.lockedUntil != (time.Time{}) && !now.Before(a.lockedUntil) {
		// Lock expired: reset window.
		delete(m.attempts, ip)
		return true, 0
	}
	if now.Sub(a.first) > loginWindow {
		delete(m.attempts, ip)
		return true, 0
	}
	return true, 0
}

// RecordLoginFailure records a failed login and locks the IP after too many failures.
func (m *Manager) RecordLoginFailure(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if len(m.attempts) >= maxAttemptKeys {
		for k, v := range m.attempts {
			if now.Sub(v.first) > loginWindow && now.After(v.lockedUntil) {
				delete(m.attempts, k)
			}
		}
		if len(m.attempts) >= maxAttemptKeys {
			m.attempts = map[string]*attempt{}
		}
	}
	a, ok := m.attempts[ip]
	if !ok || now.Sub(a.first) > loginWindow {
		m.attempts[ip] = &attempt{failures: 1, first: now}
		return
	}
	a.failures++
	if a.failures >= loginMaxFailures {
		a.lockedUntil = now.Add(loginLockDuration)
		a.failures = 0
		a.first = now
	}
}

// ResetLoginFailures clears failure counters after a successful login.
func (m *Manager) ResetLoginFailures(ip string) {
	m.mu.Lock()
	delete(m.attempts, ip)
	m.mu.Unlock()
}

// CreateSession creates a new session token + CSRF token, bounding the session table.
func (m *Manager) CreateSession() (*Session, error) {
	token, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	csrf, err := randomHex(24)
	if err != nil {
		return nil, err
	}
	now := m.now()
	s := &Session{Token: token, CSRF: csrf, Created: now, Expires: now.Add(m.ttl)}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessions) >= maxSessions {
		// Evict expired sessions first, then the oldest.
		for k, v := range m.sessions {
			if now.After(v.Expires) {
				delete(m.sessions, k)
			}
		}
		for len(m.sessions) >= maxSessions {
			var oldestKey string
			var oldest time.Time
			for k, v := range m.sessions {
				if oldestKey == "" || v.Created.Before(oldest) {
					oldestKey, oldest = k, v.Created
				}
			}
			delete(m.sessions, oldestKey)
		}
	}
	m.sessions[token] = s
	return s, nil
}

// Validate returns the session for a token if it exists and has not expired.
func (m *Manager) Validate(token string) (*Session, bool) {
	if token == "" {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[token]
	if !ok {
		return nil, false
	}
	if m.now().After(s.Expires) {
		delete(m.sessions, token)
		return nil, false
	}
	return s, true
}

// Destroy removes one session (logout).
func (m *Manager) Destroy(token string) {
	m.mu.Lock()
	delete(m.sessions, token)
	m.mu.Unlock()
}

// DestroyAll removes every session (password change).
func (m *Manager) DestroyAll() {
	m.mu.Lock()
	m.sessions = map[string]*Session{}
	m.mu.Unlock()
}

// Cleanup removes expired sessions and stale login attempt records.
func (m *Manager) Cleanup() {
	now := m.now()
	m.mu.Lock()
	for k, v := range m.sessions {
		if now.After(v.Expires) {
			delete(m.sessions, k)
		}
	}
	for k, v := range m.attempts {
		if now.Sub(v.first) > loginWindow && now.After(v.lockedUntil) {
			delete(m.attempts, k)
		}
	}
	m.mu.Unlock()
}

// StartCleanup runs Cleanup periodically until ctx is cancelled.
func (m *Manager) StartCleanup(ctx context.Context) {
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.Cleanup()
			}
		}
	}()
}

// ErrWeakPassword is returned when a password fails policy checks.
var ErrWeakPassword = errors.New("weak password")
