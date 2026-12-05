// Package admin serves the Gatehouse management API and embedded Web UI.
package admin

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pbkdf2Iter = 600000
	saltBytes  = 16
	hashBytes  = 32
	cookieName = "gh_admin"
	maxFails   = 5
)

// HashPassword derives a PBKDF2-SHA256 password hash in standard format.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password cannot be empty")
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, hashBytes)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s",
		pbkdf2Iter,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(dk)), nil
}

// VerifyPassword checks password against an encoded pbkdf2-sha256 string.
func VerifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	expected, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil || len(expected) == 0 {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, iter, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expected) == 1
}

// SetPassword hashes password and stores admin_user and admin_pass in settings.
func SetPassword(db *sql.DB, user, password string) error {
	user = strings.TrimSpace(user)
	if user == "" {
		return errors.New("username cannot be empty")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	if err := setSetting(db, "admin_user", user); err != nil {
		return err
	}
	return setSetting(db, "admin_pass", hash)
}

// HasPassword reports whether an admin password has been configured in settings.
func HasPassword(db *sql.DB) bool {
	pass, err := getSetting(db, "admin_pass")
	return err == nil && pass != ""
}

func setSetting(db *sql.DB, k, v string) error {
	_, err := db.Exec(`INSERT INTO settings(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

func getSetting(db *sql.DB, k string) (string, error) {
	var v string
	err := db.QueryRow(`SELECT v FROM settings WHERE k=?`, k).Scan(&v)
	return v, err
}

type session struct {
	user       string
	passHash   string
	issued     time.Time
	lastActive time.Time
	expires    time.Time
}

type authStore struct {
	ttl      time.Duration
	idleTTL  time.Duration
	db       *sessionDB
	mu       sync.Mutex
	sessions map[string]session
	fails    map[string][]time.Time
	attempts map[string]*ipAttemptLock
}

// ipAttemptLock is a reference-counted per-IP mutex (see lockAttempts).
type ipAttemptLock struct {
	mu   sync.Mutex
	refs int
}

func newAuthStore(ttl time.Duration) *authStore {
	return newAuthStoreWithDB(ttl, time.Hour, nil)
}

func newAuthStoreWithDB(ttl, idleTTL time.Duration, db *sessionDB) *authStore {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	if idleTTL < 0 {
		idleTTL = 0
	}
	return &authStore{
		ttl:      ttl,
		idleTTL:  idleTTL,
		db:       db,
		sessions: map[string]session{},
		fails:    map[string][]time.Time{},
	}
}

func (a *authStore) isLocked(ip string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	ts := pruneTimes(a.fails[ip], cutoff)
	if len(ts) == 0 {
		delete(a.fails, ip)
		return false
	}
	a.fails[ip] = ts
	return len(ts) >= maxFails
}

func (a *authStore) recordFail(ip string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	ts := append(pruneTimes(a.fails[ip], cutoff), now)
	a.fails[ip] = ts
}

// lockAttempts serializes credential evaluation per client IP so that the
// lockout check, the (slow) credential check and recording the failure act as
// one step: concurrent attempts from one IP cannot all pass isLocked before any
// failure is recorded. The returned func releases the lock.
func (a *authStore) lockAttempts(ip string) func() {
	a.mu.Lock()
	if a.attempts == nil {
		a.attempts = map[string]*ipAttemptLock{}
	}
	l := a.attempts[ip]
	if l == nil {
		l = &ipAttemptLock{}
		a.attempts[ip] = l
	}
	l.refs++
	a.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		a.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(a.attempts, ip)
		}
		a.mu.Unlock()
	}
}

func (a *authStore) clearFails(ip string) {
	a.mu.Lock()
	delete(a.fails, ip)
	a.mu.Unlock()
}

func (a *authStore) createSession(user, passHash string, ttl time.Duration, now time.Time) (string, error) {
	if ttl <= 0 {
		ttl = a.ttl
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	rec := session{
		user:       user,
		passHash:   passHash,
		issued:     now,
		lastActive: now,
		expires:    now.Add(ttl),
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.db != nil {
		if err := a.db.save(tok, rec, now); err != nil {
			return "", err
		}
		return tok, nil
	}
	for k, s := range a.sessions {
		if now.After(s.expires) {
			delete(a.sessions, k)
		}
	}
	a.sessions[hashSessionToken(tok)] = rec
	return tok, nil
}

func (a *authStore) verifySession(tok, currentPassHash string, maxTTL, idleTTL time.Duration, touch bool, now time.Time) (string, bool) {
	if tok == "" || currentPassHash == "" {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var s session
	var ok bool
	if a.db != nil {
		s, ok = a.db.load(tok)
	} else {
		s, ok = a.sessions[hashSessionToken(tok)]
	}
	if !ok {
		return "", false
	}
	if now.After(s.expires) ||
		(maxTTL > 0 && !s.issued.IsZero() && now.Sub(s.issued) > maxTTL) ||
		(idleTTL > 0 && !s.lastActive.IsZero() && now.Sub(s.lastActive) > idleTTL) ||
		subtle.ConstantTimeCompare([]byte(s.passHash), []byte(currentPassHash)) != 1 {
		if a.db != nil {
			a.db.delete(tok)
		} else {
			delete(a.sessions, hashSessionToken(tok))
		}
		return "", false
	}
	if touch && idleTTL > 0 && now.Sub(s.lastActive) >= touchThrottle(idleTTL) {
		s.lastActive = now
		if a.db != nil {
			a.db.touch(tok, now)
		} else {
			a.sessions[hashSessionToken(tok)] = s
		}
	}
	return s.user, true
}

func (a *authStore) clearSessions() {
	a.mu.Lock()
	if a.db != nil {
		a.db.clear()
	}
	a.sessions = map[string]session{}
	a.mu.Unlock()
}

func (a *authStore) deleteSession(tok string) {
	if tok == "" {
		return
	}
	a.mu.Lock()
	if a.db != nil {
		a.db.delete(tok)
	}
	delete(a.sessions, hashSessionToken(tok))
	a.mu.Unlock()
}

func pruneTimes(in []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(in) && !in[i].After(cutoff) {
		i++
	}
	if i == 0 {
		return in
	}
	return append([]time.Time(nil), in[i:]...)
}

func clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		// Use the right-most X-Forwarded-For entry first: it is the address the
		// trusted loopback proxy appended. Entries to its left are supplied by the
		// client and must not key the login lockout. X-Real-IP comes second:
		// some proxies (Caddy by default) pass a client's own X-Real-IP through,
		// so a client could rotate it to dodge the lockout.
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
				return last
			}
		}
		if rip := strings.TrimSpace(r.Header.Get("X-Real-IP")); rip != "" {
			return rip
		}
	}
	return host
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
