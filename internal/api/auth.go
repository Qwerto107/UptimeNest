package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const cookieName = "uptimenest_session"
const sessionAge = 7 * 24 * time.Hour

func tokenHash(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}
func newToken() (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}

func (a *Server) authenticated(r *http.Request) (bool, error) {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return false, nil
	}
	if len(cookie.Value) != 64 {
		return false, nil
	}
	var expires int64
	err = a.store.ReadDB().QueryRowContext(r.Context(), a.store.Q("SELECT expires FROM sessions WHERE token=?"), tokenHash(cookie.Value)).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return expires > time.Now().UnixMilli(), nil
}

func (a *Server) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, err := a.authenticated(r)
		if err != nil {
			fail(w, err)
			return
		}
		if !ok {
			writeError(w, 401, "请先登录管理员账户")
			return
		}
		next(w, r)
	})
}

func (a *Server) session(w http.ResponseWriter, r *http.Request) {
	var count int
	if err := a.store.ReadDB().QueryRowContext(r.Context(), "SELECT COUNT(*) FROM account").Scan(&count); err != nil {
		fail(w, err)
		return
	}
	ok, err := a.authenticated(r)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"initialized": count > 0, "authenticated": ok})
}

func (a *Server) setup(w http.ResponseWriter, r *http.Request) {
	a.setupMu.Lock()
	defer a.setupMu.Unlock()
	// 初始化完成后不再消耗登录额度，也不重复计算密码哈希。
	var count int
	if err := a.store.ReadDB().QueryRowContext(r.Context(), "SELECT COUNT(*) FROM account").Scan(&count); err != nil {
		fail(w, err)
		return
	}
	if count > 0 {
		writeError(w, 409, "管理员已设置，请直接登录")
		return
	}
	key, ok := a.passwordAttempt(w, r)
	if !ok {
		return
	}
	var body struct {
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if !decode(w, r, &body) {
		return
	}
	// 比较固定长度摘要，令牌缺失时始终拒绝初始化。
	if a.config.SetupToken == "" || subtle.ConstantTimeCompare([]byte(tokenHash(body.Token)), []byte(tokenHash(a.config.SetupToken))) != 1 {
		a.authFailures.failed(key)
		writeError(w, 403, "初始化令牌不正确，请查看本次启动日志")
		return
	}
	if !validNewPassword(w, body.Password) {
		return
	}
	if !a.bcryptSlot(w) {
		return
	}
	defer func() { <-a.bcryptSlots }()
	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), 12)
	if err != nil {
		fail(w, err)
		return
	}
	// 唯一主键保证首次设置在多进程场景下也只能成功一次。
	result, err := a.store.DB.ExecContext(r.Context(), a.store.Q("INSERT INTO account(id,password_hash) VALUES(1,?) ON CONFLICT(id) DO NOTHING"), string(hash))
	if err != nil {
		fail(w, err)
		return
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		writeError(w, 409, "管理员已设置，请直接登录")
		return
	}
	a.config.SetupToken = ""
	a.authFailures.reset(key)
	if err = a.issueSession(w, r); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 201, map[string]bool{"ok": true})
}

func validPassword(w http.ResponseWriter, password string) bool {
	if len(password) == 0 || len(password) > 72 {
		writeError(w, 400, "密码不能为空，且 UTF-8 编码后不能超过 72 字节")
		return false
	}
	return true
}

func validNewPassword(w http.ResponseWriter, password string) bool {
	if utf8.RuneCountInString(password) < 8 || len(password) > 72 {
		writeError(w, 400, "密码至少需要 8 位字符，且 UTF-8 编码后不能超过 72 字节")
		return false
	}
	return true
}

func (a *Server) login(w http.ResponseWriter, r *http.Request) {
	key, ok := a.passwordAttempt(w, r)
	if !ok {
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !validPassword(w, body.Password) {
		return
	}
	var hash string
	err := a.store.ReadDB().QueryRowContext(r.Context(), "SELECT password_hash FROM account WHERE id=1").Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 409, "请先设置管理员密码")
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	if !a.bcryptSlot(w) {
		return
	}
	defer func() { <-a.bcryptSlots }()
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(body.Password)) != nil {
		a.authFailures.failed(key)
		writeError(w, 401, "密码不正确")
		return
	}
	a.authFailures.reset(key)
	if err = a.issueSession(w, r); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *Server) requestSecure(r *http.Request) bool {
	if a.config.CookieSecure || r.TLS != nil {
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		return false
	}
	trusted, err := a.trustedProxies(r)
	if err != nil || len(trusted) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	peer = peer.WithZone("").Unmap()
	for _, prefix := range trusted {
		if prefix.Contains(peer) {
			return true
		}
	}
	return false
}

func (a *Server) setCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/api/admin", MaxAge: maxAge, HttpOnly: true, Secure: a.requestSecure(r), SameSite: http.SameSiteStrictMode})
}

func (a *Server) issueSession(w http.ResponseWriter, r *http.Request) error {
	token, err := newToken()
	if err != nil {
		return err
	}
	_, err = a.store.DB.ExecContext(r.Context(), a.store.Q("INSERT INTO sessions(token,expires) VALUES(?,?)"), tokenHash(token), time.Now().Add(sessionAge).UnixMilli())
	if err == nil {
		a.setCookie(w, r, token, int(sessionAge.Seconds()))
	}
	return err
}

func (a *Server) logout(w http.ResponseWriter, r *http.Request) {
	cookie, _ := r.Cookie(cookieName)
	if cookie != nil {
		if _, err := a.store.DB.ExecContext(r.Context(), a.store.Q("DELETE FROM sessions WHERE token=?"), tokenHash(cookie.Value)); err != nil {
			fail(w, err)
			return
		}
	}
	a.setCookie(w, r, "", -1)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *Server) password(w http.ResponseWriter, r *http.Request) {
	key, ok := a.passwordAttempt(w, r)
	if !ok {
		return
	}
	var body struct {
		Current  string `json:"current"`
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !validNewPassword(w, body.Password) {
		return
	}
	var hash string
	if err := a.store.ReadDB().QueryRowContext(r.Context(), "SELECT password_hash FROM account WHERE id=1").Scan(&hash); err != nil {
		fail(w, err)
		return
	}
	if !a.bcryptSlot(w) {
		return
	}
	defer func() { <-a.bcryptSlots }()
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(body.Current)) != nil {
		a.authFailures.failed(key)
		writeError(w, 400, "当前密码不正确")
		return
	}
	a.authFailures.reset(key)
	newHash, err := bcrypt.GenerateFromPassword([]byte(body.Password), 12)
	if err != nil {
		fail(w, err)
		return
	}
	token, err := newToken()
	if err != nil {
		fail(w, err)
		return
	}
	tx, err := a.store.DB.BeginTx(r.Context(), nil)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(r.Context(), a.store.Q("UPDATE account SET password_hash=? WHERE id=1 AND password_hash=?"), string(newHash), hash)
	if err != nil {
		fail(w, err)
		return
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		writeError(w, 409, "密码已更新，请重新登录")
		return
	}
	if _, err = tx.ExecContext(r.Context(), "DELETE FROM sessions"); err != nil {
		fail(w, err)
		return
	}
	if _, err = tx.ExecContext(r.Context(), a.store.Q("INSERT INTO sessions(token,expires) VALUES(?,?)"), tokenHash(token), time.Now().Add(sessionAge).UnixMilli()); err != nil {
		fail(w, err)
		return
	}
	if err = tx.Commit(); err != nil {
		fail(w, err)
		return
	}
	a.setCookie(w, r, token, int(sessionAge.Seconds()))
	writeJSON(w, 200, map[string]bool{"ok": true})
}
