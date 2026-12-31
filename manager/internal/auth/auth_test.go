package auth

import (
	"strings"
	"testing"
	"time"
)

func TestPasswordPolicyAndHash(t *testing.T) {
	if err := ValidatePasswordPolicy("short"); err == nil {
		t.Fatal("short password accepted")
	}
	if err := ValidatePasswordPolicy(strings.Repeat("a", 200)); err == nil {
		t.Fatal("overlong password accepted")
	}
	hash, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$2a$") || len(hash) != 60 {
		t.Fatalf("unexpected bcrypt hash format: %q", hash)
	}
	if !CheckPassword(hash, "correct-horse-battery") || CheckPassword(hash, "wrong-password") {
		t.Fatal("password verification broken")
	}
	if CheckPassword("", "anything") || CheckPassword(hash, "") {
		t.Fatal("empty credentials must never verify")
	}
}

func TestSessionsLifecycle(t *testing.T) {
	m := New("", 50*time.Millisecond)
	if m.HasPassword() {
		t.Fatal("empty manager should not report password")
	}
	s1, err := m.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := m.CreateSession()
	if s1.Token == s2.Token || s1.CSRF == s2.CSRF || len(s1.Token) != 64 || len(s1.CSRF) != 48 {
		t.Fatalf("token/csrf not random: %+v %+v", s1, s2)
	}
	if _, ok := m.Validate(s1.Token); !ok {
		t.Fatal("fresh session should validate")
	}
	time.Sleep(70 * time.Millisecond)
	if _, ok := m.Validate(s1.Token); ok {
		t.Fatal("expired session should not validate")
	}
	// Destroy and DestroyAll.
	s3, _ := m.CreateSession()
	m.Destroy(s3.Token)
	if _, ok := m.Validate(s3.Token); ok {
		t.Fatal("destroyed session still valid")
	}
	s4, _ := m.CreateSession()
	m.SetPasswordHash("$2a$11$whatever")
	if _, ok := m.Validate(s4.Token); ok {
		t.Fatal("password change must invalidate sessions")
	}
	// Session table is bounded.
	for i := 0; i < maxSessions+40; i++ {
		_, _ = m.CreateSession()
	}
	m.mu.Lock()
	n := len(m.sessions)
	m.mu.Unlock()
	if n > maxSessions {
		t.Fatalf("session table exceeded bound: %d", n)
	}
	m.Cleanup()
}

func TestLoginRateLimit(t *testing.T) {
	m := New("", time.Hour)
	ip := "203.0.113.7"
	if ok, _ := m.LoginAllowed(ip); !ok {
		t.Fatal("fresh ip must be allowed")
	}
	for i := 0; i < loginMaxFailures; i++ {
		m.RecordLoginFailure(ip)
	}
	ok, wait := m.LoginAllowed(ip)
	if ok || wait <= 0 {
		t.Fatalf("expected lock after %d failures, ok=%v wait=%v", loginMaxFailures, ok, wait)
	}
	// Other IPs are not affected.
	if ok, _ := m.LoginAllowed("203.0.113.8"); !ok {
		t.Fatal("lock leaked to another IP")
	}
	// Simulate lock expiry.
	m.mu.Lock()
	m.attempts[ip].lockedUntil = time.Now().Add(-time.Second)
	m.mu.Unlock()
	if ok, _ := m.LoginAllowed(ip); !ok {
		t.Fatal("ip should be allowed after lock expiry")
	}
	// Success reset.
	m.RecordLoginFailure(ip)
	m.ResetLoginFailures(ip)
	m.mu.Lock()
	_, exists := m.attempts[ip]
	m.mu.Unlock()
	if exists {
		t.Fatal("ResetLoginFailures did not clear state")
	}
}

func TestGeneratePassword(t *testing.T) {
	a, err := GeneratePassword(20)
	if err != nil || len(a) != 20 {
		t.Fatalf("GeneratePassword: %q %v", a, err)
	}
	if err := ValidatePasswordPolicy(a); err != nil {
		t.Fatalf("generated password fails own policy: %v", err)
	}
	b, _ := GeneratePassword(20)
	if a == b {
		t.Fatal("passwords are not random")
	}
}
