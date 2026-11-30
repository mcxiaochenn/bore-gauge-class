package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	pbkdfIter    = 120000 // PBKDF2-HMAC-SHA256 迭代次数
	sessionTTL   = 12 * time.Hour
	loginWindow  = 5 * time.Minute
	loginMaxFail = 10
)

/* ---------------------------------------------------------------- 口令 */

func b64(b []byte) string { return base64.RawStdEncoding.EncodeToString(b) }

// hashPassword 产出 pbkdf2-sha256$iter$salt$hash，只用标准库。
func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdfIter, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdfIter, b64(salt), b64(key)), nil
}

func verifyPassword(encoded, pw string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1000 || iter > 5_000_000 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

/* ---------------------------------------------------------------- 会话 */

type sessionRec struct {
	user string
	exp  time.Time
}

// sessionStore 是内存会话表：服务重启后所有人需要重新登录。
type sessionStore struct {
	mu sync.Mutex
	m  map[string]sessionRec
}

func newSessionStore() *sessionStore {
	return &sessionStore{m: map[string]sessionRec{}}
}

func (s *sessionStore) create(user string) string {
	tok := randSecret(32)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.m {
		if now.After(v.exp) {
			delete(s.m, k)
		}
	}
	s.m[tok] = sessionRec{user: user, exp: now.Add(sessionTTL)}
	return tok
}

// lookup 命中则顺延有效期（滑动过期）。
func (s *sessionStore) lookup(tok string) (string, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.m[tok]
	if !ok {
		return "", false
	}
	if now.After(rec.exp) {
		delete(s.m, tok)
		return "", false
	}
	rec.exp = now.Add(sessionTTL)
	s.m[tok] = rec
	return rec.user, true
}

func (s *sessionStore) drop(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, tok)
}

// dropUser 在账号被删除时踢掉它的全部会话。
func (s *sessionStore) dropUser(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.m {
		if v.user == user {
			delete(s.m, k)
		}
	}
}

/* ---------------------------------------------------------------- 登录限速 */

type limitRec struct {
	fails int
	first time.Time
}

// loginLimiter 按用户名计数。反代之后 RemoteAddr 全是 127.0.0.1，按 IP 没意义。
type loginLimiter struct {
	mu sync.Mutex
	m  map[string]*limitRec
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{m: map[string]*limitRec{}}
}

// allowed 返回是否放行，以及被限流时还要等多少秒。
func (l *loginLimiter) allowed(user string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.m[user]
	if !ok {
		return true, 0
	}
	if time.Since(rec.first) > loginWindow {
		delete(l.m, user)
		return true, 0
	}
	if rec.fails >= loginMaxFail {
		wait := int((loginWindow - time.Since(rec.first)).Seconds()) + 1
		return false, wait
	}
	return true, 0
}

func (l *loginLimiter) fail(user string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.m[user]
	if !ok || time.Since(rec.first) > loginWindow {
		l.m[user] = &limitRec{fails: 1, first: time.Now()}
		return
	}
	rec.fails++
}

func (l *loginLimiter) reset(user string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, user)
}

/* ---------------------------------------------------------------- 杂项 */

func randSecret(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// validUsername 允许中英文、数字、下划线和连字符，2–20 个字符。
func validUsername(s string) bool {
	r := []rune(s)
	if len(r) < 2 || len(r) > 20 {
		return false
	}
	for _, c := range r {
		if !(unicode.IsLetter(c) || unicode.IsDigit(c) || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validPassword(s string) bool {
	n := len([]rune(s))
	return n >= 8 && n <= 128
}

// encodeTeacher / decodeTeacher：学生入口里带的老师账号编码，URL 安全、无 padding。
func encodeTeacher(name string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(name))
}

func decodeTeacher(code string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(code)
	if err != nil || len(b) == 0 || len(b) > 64 {
		return "", false
	}
	return string(b), true
}
