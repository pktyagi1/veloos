// Tests for passwords, sessions and login rate limiting. A fake clock (the
// Manager.now field) lets tests jump forward in time without sleeping.
package auth

import (
	"errors"
	"runtime"
	"testing"
	"time"
)

// TestPasswordAndSessionLifecycle covers creating a credential, logging in,
// looking up the session, logging out, and expiry after sessionLifetime (8 h).
func TestPasswordAndSessionLifecycle(t *testing.T) {
	// This password is only a test input, never an application default.
	const password = "test-only-password-123"
	credential, err := NewCredential("admin", password)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(credential)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	if _, _, err := manager.Login("admin", "wrong"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	id, session, err := manager.Login("admin", password)
	if err != nil {
		t.Fatal(err)
	}
	if session.Role != "admin" || session.CSRF == "" || id == session.CSRF {
		t.Fatalf("invalid session: %+v", session)
	}
	if session.ID == "" || session.ID == id {
		t.Fatal("management ID must be present and distinct from the cookie token")
	}
	if found, ok := manager.Lookup(id); !ok || found.Username != "admin" {
		t.Fatal("new session not found")
	}
	listed := manager.Sessions(session.ID)
	if len(listed) != 1 || !listed[0].Current || listed[0].ID != session.ID {
		t.Fatalf("session inventory=%+v", listed)
	}
	if manager.RevokeSession(id) {
		t.Fatal("cookie token was accepted as a management ID")
	}
	manager.Logout(id)
	if _, ok := manager.Lookup(id); ok {
		t.Fatal("logout did not revoke session")
	}
	id, _, err = manager.Login("admin", password)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(sessionLifetime)
	if _, ok := manager.Lookup(id); ok {
		t.Fatal("expired session accepted")
	}
}

func TestSessionInventoryAndRevocation(t *testing.T) {
	credential, err := NewCredential("admin", "test-only-password-123")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(credential)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	firstCookie, first, err := manager.Login("admin", "test-only-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	secondCookie, second, err := manager.Login("admin", "test-only-password-123")
	if err != nil {
		t.Fatal(err)
	}
	listed := manager.Sessions(first.ID)
	if len(listed) != 2 || listed[0].Current || listed[0].ID != second.ID || !listed[1].Current || listed[1].ID != first.ID {
		t.Fatalf("sessions are not sorted or current session is wrong: %+v", listed)
	}
	if !manager.RevokeSession(second.ID) {
		t.Fatal("active management ID was not revoked")
	}
	if _, ok := manager.Lookup(secondCookie); ok {
		t.Fatal("revoked session remained active")
	}
	if _, ok := manager.Lookup(firstCookie); !ok {
		t.Fatal("revoking another session affected the current session")
	}
	if manager.RevokeSession(second.ID) {
		t.Fatal("revoked session was reported as active")
	}
}

// TestLoginRateLimitExpires checks that a 6th attempt within a minute is refused
// and that attempts are allowed again after the window ends.
func TestLoginRateLimitExpires(t *testing.T) {
	manager := &Manager{attempts: make(map[string]attempt)}
	now := time.Now()
	manager.now = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		if !manager.AllowLogin("127.0.0.1") {
			t.Fatal("login blocked before limit")
		}
	}
	if manager.AllowLogin("127.0.0.1") {
		t.Fatal("login accepted after limit")
	}
	now = now.Add(time.Minute)
	if !manager.AllowLogin("127.0.0.1") {
		t.Fatal("limit did not reset")
	}
}

// TestInvalidCredentialsRejected checks that too-short passwords cannot be
// turned into a credential, and that an empty/damaged credential is refused.
func TestInvalidCredentialsRejected(t *testing.T) {
	for _, password := range []string{"short", ""} {
		if _, err := NewCredential("admin", password); err == nil {
			t.Fatal("weak password accepted")
		}
	}
	if _, err := NewManager(Credential{}); err == nil {
		t.Fatal("invalid credential file accepted")
	}
}

func TestLoginReleasesHashMemory(t *testing.T) {
	const password = "test-only-password-123"
	credential, err := NewCredential("admin", password)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(credential)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, username, password string
		valid                    bool
	}{
		{"success", "admin", password, true},
		{"wrong-password", "admin", "wrong", false},
		{"wrong-username", "unknown", password, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			id, _, err := manager.Login(test.username, test.password)
			runtime.ReadMemStats(&after)
			if test.valid && err != nil || !test.valid && !errors.Is(err, ErrCredentials) {
				t.Fatalf("login: %v", err)
			}
			if test.valid {
				if _, ok := manager.Lookup(id); !ok {
					t.Fatal("login session was lost during reclamation")
				}
				manager.Logout(id)
			}
			// Allow allocator noise, but not a retained 64 MiB hash workspace.
			const allowance = 16 << 20
			if after.HeapAlloc > before.HeapAlloc+allowance {
				t.Fatalf("login retained hash allocation: before=%d after=%d", before.HeapAlloc, after.HeapAlloc)
			}
			beforeRetained := before.HeapSys - before.HeapReleased
			afterRetained := after.HeapSys - after.HeapReleased
			if afterRetained > beforeRetained+allowance {
				t.Fatalf("login retained heap pages: before=%d after=%d", beforeRetained, afterRetained)
			}
		})
	}
}

func BenchmarkLogin(b *testing.B) {
	const password = "test-only-password-123"
	credential, err := NewCredential("admin", password)
	if err != nil {
		b.Fatal(err)
	}
	manager, err := NewManager(credential)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id, _, err := manager.Login("admin", password)
		if err != nil {
			b.Fatal(err)
		}
		manager.Logout(id)
	}
}
