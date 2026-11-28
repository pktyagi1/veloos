// Package auth handles signing in: checking the administrator's password,
// creating login sessions, and slowing down password-guessing attacks.
//
// How login works, step by step:
//  1. `velod init` turns the administrator's password into a "hash" using
//     Argon2id (see NewCredential) and saves only that hash to admin.json.
//     The plain password is never stored anywhere.
//  2. At login we hash the typed password the same way and compare the two
//     hashes (see Manager.Login). Equal hashes mean the password is correct.
//  3. On success we create a Session and give the browser a random session ID
//     in a cookie. Later requests send that cookie back and we look it up
//     (see Manager.Lookup).
//
// This package knows nothing about HTTP or containers. Keeping it independent
// makes it easy to test and to reuse later (for example for multiple users/RBAC).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	// Argon2id settings. Argon2id is a password-hashing algorithm designed to be
	// slow and memory-hungry on purpose, so an attacker who steals admin.json
	// cannot cheaply try billions of guesses.
	//   - argonTime:    number of passes over memory (more = slower)
	//   - memoryKiB:    memory used per hash (64 MiB)
	//   - argonThreads: CPU threads used per hash
	//   - keyLength:    size of the resulting hash in bytes
	argonTime    = 3
	memoryKiB    = 64 * 1024
	argonThreads = 2
	keyLength    = 32
	saltLength   = 16

	// credentialVersion is saved in admin.json. If we ever change the Argon2
	// settings above, we bump this number so an old file is never checked with
	// the wrong settings.
	credentialVersion = 1

	// Password length limits in bytes. The upper limit stops someone from sending
	// a huge password just to make hashing slow.
	minPasswordBytes = 12
	maxPasswordBytes = 1024

	// How long a login stays valid before the user must sign in again.
	sessionLifetime = 8 * time.Hour

	// Maximum simultaneous sessions, so repeated logins cannot use unlimited memory.
	maxSessions = 32

	// Login rate limit: at most maxLoginAttempts per client within loginWindow.
	maxLoginAttempts = 5
	loginWindow      = time.Minute

	// The only role in this first version. Real RBAC (viewer/operator/admin)
	// is planned for a later release.
	roleAdmin = "admin"
)

// ErrCredentials is returned for a wrong username OR a wrong password. Using one
// shared error is intentional: telling the user which part was wrong would help
// an attacker discover valid usernames.
var ErrCredentials = errors.New("invalid username or password")

// Credential is the content of admin.json. It holds a password-derived hash and
// its salt, never the plain password.
type Credential struct {
	Version  int    `json:"version"`
	Username string `json:"username"`
	// Salt is random data mixed into the hash so that two users with the same
	// password still get different hashes. Stored as base64 text.
	Salt string `json:"salt"`
	Hash string `json:"hash"` // Argon2id output, base64 text
}

// Session describes one signed-in browser.
//
// Only a random session ID is placed in the cookie; this struct stays on the
// server. The CSRF token is sent to the browser's JavaScript, which must echo
// it back in a header on every request that changes something (see api package).
type Session struct {
	ID       string    `json:"-"`
	Username string    `json:"username"`
	Role     string    `json:"role"`
	CSRF     string    `json:"csrf_token"`
	Created  time.Time `json:"created_at"`
	Expires  time.Time `json:"expires_at"`
}

// SessionInfo is the safe, non-secret view exposed by session management.
type SessionInfo struct {
	ID       string    `json:"id"`
	Username string    `json:"username"`
	Role     string    `json:"role"`
	Created  time.Time `json:"created_at"`
	Expires  time.Time `json:"expires_at"`
	Current  bool      `json:"current"`
}

// attempt counts login tries for one client within the current time window.
type attempt struct {
	count int       // tries so far in this window
	reset time.Time // when the window ends and the count starts over
}

// Manager stores the administrator credential and all active sessions.
//
// A web server handles many requests at the same time (each in its own
// goroutine), so shared maps must be protected by a lock (mutex). We use two:
//   - mu protects the sessions and attempts maps (fast operations).
//   - verify makes password hashing run one at a time. Each hash uses 64 MiB of
//     memory, so this caps memory use during a burst of logins. Because it is a
//     separate lock, a slow login never blocks normal page refreshes.
type Manager struct {
	credential Credential
	salt, hash []byte // decoded (binary) versions of credential.Salt/Hash

	mu       sync.Mutex
	verify   sync.Mutex
	sessions map[[32]byte]Session // key = SHA-256 of the session ID (see sessionKey)
	attempts map[string]attempt   // key = client IP address

	// now returns the current time. It is a field rather than a direct call to
	// time.Now so tests can replace it with a fake clock.
	now func() time.Time
}

// NewCredential validates a username and password and produces the Credential
// that `velod init` saves to admin.json.
func NewCredential(username, password string) (Credential, error) {
	if username == "" || strings.TrimSpace(username) != username {
		return Credential{}, fmt.Errorf("username must be nonempty with no surrounding whitespace")
	}
	if len(password) < minPasswordBytes || len(password) > maxPasswordBytes {
		return Credential{}, fmt.Errorf("password must be between %d and %d bytes", minPasswordBytes, maxPasswordBytes)
	}
	// crypto/rand gives unpredictable random bytes suitable for security.
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return Credential{}, fmt.Errorf("generate password salt: %w", err)
	}
	key := derive(password, salt)
	return Credential{
		Version:  credentialVersion,
		Username: username,
		Salt:     base64.RawStdEncoding.EncodeToString(salt),
		Hash:     base64.RawStdEncoding.EncodeToString(key),
	}, nil
}

// NewManager checks a Credential loaded from disk and returns a ready Manager.
// It fails early on a damaged or unknown file rather than at the first login.
func NewManager(credential Credential) (*Manager, error) {
	if credential.Version != credentialVersion {
		return nil, fmt.Errorf("unsupported administrator credential version")
	}
	salt, err := base64.RawStdEncoding.DecodeString(credential.Salt)
	if err != nil || len(salt) != saltLength {
		return nil, fmt.Errorf("invalid administrator salt")
	}
	hash, err := base64.RawStdEncoding.DecodeString(credential.Hash)
	if err != nil || len(hash) != keyLength || credential.Username == "" {
		return nil, fmt.Errorf("invalid administrator credential")
	}
	return &Manager{
		credential: credential, salt: salt, hash: hash,
		sessions: make(map[[32]byte]Session),
		attempts: make(map[string]attempt), now: time.Now,
	}, nil
}

// derive runs Argon2id. The same password and salt always give the same result,
// which is how a login is checked against the stored hash.
func derive(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, argonTime, memoryKiB, argonThreads, keyLength)
}

// sessionKey turns a session ID into the map key we store.
// We keep only a SHA-256 hash of the ID, so even if server memory were dumped,
// the real cookie values could not be read back out of the map.
func sessionKey(id string) [32]byte {
	return sha256.Sum256([]byte(id))
}

// AllowLogin reports whether the given client may try to log in right now.
// Each client gets maxLoginAttempts tries per loginWindow; extra tries are refused.
// The client is identified by IP address. Only local clients can connect in
// this version, and proxy headers (which could be faked) are ignored.
func (m *Manager) AllowLogin(client string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()

	// Forget windows that have ended, so the map cannot grow without limit.
	for key, entry := range m.attempts {
		if !now.Before(entry.reset) {
			delete(m.attempts, key)
		}
	}

	// Reading a missing map key gives the "zero value": count 0, zero time.
	entry := m.attempts[client]
	if entry.reset.IsZero() {
		entry.reset = now.Add(loginWindow) // first try: open a new window
	}
	if entry.count >= maxLoginAttempts {
		return false
	}
	entry.count++
	m.attempts[client] = entry
	return true
}

// Login checks a username and password. On success it returns the new session
// ID (to put in the cookie) and the Session details.
func (m *Manager) Login(username, password string) (string, Session, error) {
	if len(password) > maxPasswordBytes {
		return "", Session{}, ErrCredentials
	}

	// Hash the typed password. Only one hash runs at a time (see Manager docs).
	m.verify.Lock()
	candidate := derive(password, m.salt)
	// Return Argon2's temporary 64 MiB workspace before another hash starts.
	// Otherwise a quiet daemon can retain multiple workspaces between GCs.
	debug.FreeOSMemory()
	m.verify.Unlock()

	// ConstantTimeCompare takes the same time whether the first or the last byte
	// differs. A normal comparison stops early, and an attacker could measure
	// that timing difference to learn the hash bit by bit.
	if subtle.ConstantTimeCompare(candidate, m.hash) != 1 || username != m.credential.Username {
		return "", Session{}, ErrCredentials
	}

	// Keep the public management ID separate from both bearer/session and CSRF tokens.
	id, err := randomToken()
	if err != nil {
		return "", Session{}, err
	}
	managementID, err := randomToken()
	if err != nil {
		return "", Session{}, err
	}
	csrf, err := randomToken()
	if err != nil {
		return "", Session{}, err
	}
	now := m.now()
	session := Session{ID: managementID, Username: username, Role: roleAdmin, CSRF: csrf, Created: now, Expires: now.Add(sessionLifetime)}

	m.mu.Lock()
	defer m.mu.Unlock()
	// Remove expired sessions first, then enforce the session cap, so repeated
	// logins cannot make the daemon's memory grow forever.
	for key, value := range m.sessions {
		if !m.now().Before(value.Expires) {
			delete(m.sessions, key)
		}
	}
	if len(m.sessions) >= maxSessions {
		return "", Session{}, fmt.Errorf("administrator session limit reached; log out an existing session")
	}
	m.sessions[sessionKey(id)] = session
	return id, session, nil
}

// Sessions returns active sessions without exposing their cookie or CSRF tokens.
func (m *Manager) Sessions(currentID string) []SessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	sessions := make([]SessionInfo, 0, len(m.sessions))
	for key, session := range m.sessions {
		if !now.Before(session.Expires) {
			delete(m.sessions, key)
			continue
		}
		sessions = append(sessions, SessionInfo{
			ID: session.ID, Username: session.Username, Role: session.Role,
			Created: session.Created, Expires: session.Expires, Current: session.ID == currentID,
		})
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].Created.After(sessions[j].Created)
	})
	return sessions
}

// RevokeSession ends the active session identified by its non-secret management ID.
func (m *Manager) RevokeSession(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for key, session := range m.sessions {
		if !now.Before(session.Expires) {
			delete(m.sessions, key)
			continue
		}
		if session.ID == id {
			delete(m.sessions, key)
			return true
		}
	}
	return false
}

// Lookup finds the session for a cookie value. It returns false if the session
// does not exist or has expired (an expired one is deleted at the same time).
func (m *Manager) Lookup(id string) (Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := sessionKey(id)
	session, ok := m.sessions[key]
	if !ok || !m.now().Before(session.Expires) {
		delete(m.sessions, key)
		return Session{}, false
	}
	return session, true
}

// Logout ends a session. Logging out an unknown ID does nothing.
func (m *Manager) Logout(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, sessionKey(id))
}

// randomToken returns 32 random bytes encoded as URL-safe text.
// 32 bytes (256 bits) is far too many possibilities for anyone to guess.
func randomToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}
