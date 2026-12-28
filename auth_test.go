package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// 会话签名必须能防篡改：改一个字符就失效。
func TestSessionSignVerify(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	exp := time.Now().Add(time.Hour)
	fp := pwFingerprint("$2a$10$abcdefghijklmnopqrstuv")
	tok := signSession(key, "alice", exp, fp)
	if got, gotFP := verifySession(key, tok); got != "alice" || gotFP != fp {
		t.Fatalf("正常 token 应返回 alice/%s，实际 %q/%q", fp, got, gotFP)
	}
	// 篡改载荷
	if got, _ := verifySession(key, "x"+tok); got != "" {
		t.Fatalf("篡改后应失效，实际 %q", got)
	}
	// 换密钥
	if got, _ := verifySession([]byte("ffffffffffffffffffffffffffffffff"), tok); got != "" {
		t.Fatalf("换密钥后应失效，实际 %q", got)
	}
	// 过期
	old := signSession(key, "alice", time.Now().Add(-time.Minute), fp)
	if got, _ := verifySession(key, old); got != "" {
		t.Fatalf("过期 token 应失效，实际 %q", got)
	}
	// 旧格式（没有密码指纹的两段载荷）一律不认
	legacy := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("alice|%d", exp.Unix())))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(fmt.Sprintf("alice|%d", exp.Unix())))
	legacy += "." + hex.EncodeToString(mac.Sum(nil))
	if got, _ := verifySession(key, legacy); got != "" {
		t.Fatalf("旧格式 token 应失效，实际 %q", got)
	}
}

// 改密码后旧会话必须失效：同一张 Cookie 不能再登进去。
func TestSessionInvalidatedOnPasswordChange(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	oldHash := "$2a$10$oldoldoldoldoldoldoldold"
	h := &Handler{
		authCfg: authConfig{Enabled: true, SessionKey: key, Users: map[string]string{"alice": oldHash}},
		auth:    newAuthState(authConfig{}),
	}
	tok := signSession(key, "alice", time.Now().Add(time.Hour), pwFingerprint(oldHash))
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	if got := h.sessionUser(req); got != "alice" {
		t.Fatalf("密码未变时应保持登录，实际 %q", got)
	}
	// 模拟改密码
	h.authCfg.Users["alice"] = "$2a$10$newnewnewnewnewnewnewnew"
	if got := h.sessionUser(req); got != "" {
		t.Fatalf("改密码后旧会话应失效，实际 %q", got)
	}
	// 模拟删账号
	delete(h.authCfg.Users, "alice")
	if got := h.sessionUser(req); got != "" {
		t.Fatalf("删账号后旧会话应失效，实际 %q", got)
	}
}

// 登录失败超过阈值后应被限流，窗口过期后恢复。
func TestLoginRateLimit(t *testing.T) {
	st := newAuthState(authConfig{})
	ip := "10.0.0.9"
	for i := 0; i < loginMaxFail; i++ {
		if !st.allowLogin(ip) {
			t.Fatalf("第 %d 次之前不该被限流", i+1)
		}
		st.noteLogin(ip, false)
	}
	if st.allowLogin(ip) {
		t.Fatal("达到上限后应被限流")
	}
	// 手动把窗口拨到过去，模拟 15 分钟之后
	st.mu.Lock()
	st.fails[ip].first = time.Now().Add(-loginWindow - time.Second)
	st.mu.Unlock()
	if !st.allowLogin(ip) {
		t.Fatal("窗口过期后应恢复")
	}
	// 成功登录清零
	st.noteLogin(ip, true)
	if !st.allowLogin(ip) {
		t.Fatal("登录成功后计数应清零")
	}
}

// 默认配置下，任何 XFF / X-Real-IP 都不能改变限流键（F1 回归）。
// 这直接锁死"每次换一个假 XFF 就绕过 5 次/15 分钟限制"的攻击。
func TestClientIPIgnoresSpoofedForwardedHeadersByDefault(t *testing.T) {
	st := newAuthState(authConfig{}) // TrustedProxies 为空 = 默认安全
	req := func(remote, xff, real string) *http.Request {
		r := httptest.NewRequest("POST", "/api/login", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		if real != "" {
			r.Header.Set("X-Real-IP", real)
		}
		return r
	}
	// 本机直连：换 XFF 不改变键
	got := st.clientIP(req("127.0.0.1:54321", "8.8.8.8", "1.2.3.4"))
	if got != "127.0.0.1" {
		t.Fatalf("默认不该采信伪造 XFF，期望 127.0.0.1，实际 %q", got)
	}
	// 公网直连：同样不采信
	got = st.clientIP(req("203.0.113.5:1234", "9.9.9.9", "4.3.2.1"))
	if got != "203.0.113.5" {
		t.Fatalf("公网直连的 XFF 应被忽略，实际 %q", got)
	}
	// 攻击场景：同一来源带 100 个随机 XFF，限流键必须始终相同
	keys := map[string]bool{}
	for i := 0; i < 100; i++ {
		keys[st.clientIP(req("127.0.0.1:1", fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255), ""))] = true
	}
	if len(keys) != 1 {
		t.Fatalf("随机 XFF 造出了 %d 个不同限流键: %v", len(keys), keys)
	}
}

// 显式配置可信代理后，XFF 从右向左跳过可信跳，取第一个不可信地址（F1）。
func TestClientIPWithTrustedProxy(t *testing.T) {
	st := newAuthState(authConfig{TrustedProxies: []string{"127.0.0.0/8", "10.0.0.0/8"}})
	// 直连来自可信反代 127.0.0.1；链右端 10.0.0.1 也是可信代理跳；真正客户端是 203.0.113.9
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	if got := st.clientIP(r); got != "203.0.113.9" {
		t.Fatalf("可信代理链应取最右端非可信地址，实际 %q", got)
	}
	// 多级不可信跳：仍从右往左，取最靠近可信代理的那一跳
	r2 := httptest.NewRequest("GET", "/", nil)
	r2.RemoteAddr = "10.1.2.3:9999"
	r2.Header.Set("X-Forwarded-For", "1.1.1.1, 2.2.2.2, 3.3.3.3")
	if got := st.clientIP(r2); got != "3.3.3.3" {
		t.Fatalf("多级链应取 3.3.3.3，实际 %q", got)
	}
	// X-Real-IP 兜底
	r3 := httptest.NewRequest("GET", "/", nil)
	r3.RemoteAddr = "127.0.0.1:1"
	r3.Header.Set("X-Real-IP", "198.51.100.7")
	if got := st.clientIP(r3); got != "198.51.100.7" {
		t.Fatalf("X-Real-IP 应被采信，实际 %q", got)
	}
	// 直连方不可信时，即使配了可信列表也不采信头
	r4 := httptest.NewRequest("GET", "/", nil)
	r4.RemoteAddr = "172.16.0.9:1"
	r4.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := st.clientIP(r4); got != "172.16.0.9" {
		t.Fatalf("直连方不在白名单应忽略 XFF，实际 %q", got)
	}
	// 全部跳都可信时退化为直连 IP，不能返回空串
	r5 := httptest.NewRequest("GET", "/", nil)
	r5.RemoteAddr = "127.0.0.1:1"
	r5.Header.Set("X-Forwarded-For", "10.0.0.1")
	if got := st.clientIP(r5); got != "127.0.0.1" {
		t.Fatalf("全可信链应退化为直连 IP，实际 %q", got)
	}
}

// 解析配置：CIDR 与裸 IP 都生效，非法条目被忽略（F1）。
func TestParseTrustedProxies(t *testing.T) {
	trusted := parseTrustedProxies([]string{"127.0.0.0/8", "10.0.0.1", "not-an-ip", ""})
	if len(trusted) != 2 {
		t.Fatalf("期望解析出 2 个网段，实际 %d", len(trusted))
	}
	if !ipTrusted(net.ParseIP("127.5.5.5"), trusted) || !ipTrusted(net.ParseIP("10.0.0.1"), trusted) {
		t.Fatal("合法条目应能匹配")
	}
	if ipTrusted(net.ParseIP("8.8.8.8"), trusted) {
		t.Fatal("未配置的 IP 不该被当成可信代理")
	}
}

// fails map 的过期记录必须能被清掉（F1 内存增长回归）。
func TestFailsSweepExpired(t *testing.T) {
	st := newAuthState(authConfig{})
	st.fails["old"] = &failRec{n: loginMaxFail, first: time.Now().Add(-loginWindow - time.Second)}
	st.fails["fresh"] = &failRec{n: 1, first: time.Now()}
	if n := st.sweepExpired(); n != 1 {
		t.Fatalf("应清掉 1 条过期记录，实际 %d", n)
	}
	if _, ok := st.fails["old"]; ok {
		t.Fatal("过期记录仍在 fails 里")
	}
	if _, ok := st.fails["fresh"]; !ok {
		t.Fatal("未过期记录被误删")
	}
	// 幂等：再清一次应为 0
	if n := st.sweepExpired(); n != 0 {
		t.Fatalf("重复清理不该再删东西，实际 %d", n)
	}
}

// 大量不同 IP 失败不能让 fails map 无限增长（F1 容量上限回归）。
func TestFailsMapCapacityBounded(t *testing.T) {
	st := newAuthState(authConfig{})
	total := maxFailKeys + 500
	for i := 0; i < total; i++ {
		ip := fmt.Sprintf("10.2.%d.%d", (i>>8)&255, i&255)
		st.noteLogin(ip, false)
	}
	if len(st.fails) > maxFailKeys {
		t.Fatalf("fails map 超出上限: %d > %d", len(st.fails), maxFailKeys)
	}
	if len(st.fails) < maxFailKeys/2 {
		t.Fatalf("淘汰过头，只剩 %d 条，限流会失效", len(st.fails))
	}
	// 最近失败的 IP 必须仍在跟踪中
	last := fmt.Sprintf("10.2.%d.%d", ((total-1)>>8)&255, (total-1)&255)
	if _, ok := st.fails[last]; !ok {
		t.Fatal("最新失败 IP 被淘汰了 —— 攻击者仍能绕过限流")
	}
}

// 会话用 '|' 分隔 payload，用户名里必须禁 '|'（F6）。
func TestValidUserNameRejectsPipe(t *testing.T) {
	for _, n := range []string{"alice|bob", "a|", "|a", "a|b|c"} {
		if validUserName(n) {
			t.Errorf("用户名 %q 含竖线应被拒绝", n)
		}
	}
	// 正常用户名（含中文、点、下划线、连字符）不能误伤
	for _, n := range []string{"alice", "张三", "john.doe", "a_b-c"} {
		if !validUserName(n) {
			t.Errorf("正常用户名 %q 不该被拒绝", n)
		}
	}
}

// 未登录请求 API 应 401，页面应 302 到登录页。
func TestAuthWrapGate(t *testing.T) {
	h := &Handler{authCfg: authConfig{Enabled: true, SessionKey: []byte("0123456789abcdef0123456789abcdef"), Users: map[string]string{}}, auth: newAuthState(authConfig{})}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	wrapped := h.authWrap(next)

	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/api/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录 API 应 401，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/review.html", nil))
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "/login.html") {
		t.Fatalf("未登录页面应 302 到登录页，实际 %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// 登录页本身必须放行
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/login.html", nil))
	if rec.Code != 200 {
		t.Fatalf("登录页应放行，实际 %d", rec.Code)
	}
}

// 已登录但跨站 POST 必须被拒（CSRF 兜底）。
func TestAuthWrapCSRF(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	hash := "$2a$10$abcdefghijklmnopqrstuv"
	h := &Handler{authCfg: authConfig{Enabled: true, SessionKey: key, Users: map[string]string{"alice": hash}}, auth: newAuthState(authConfig{})}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	wrapped := h.authWrap(next)

	req := httptest.NewRequest("POST", "/api/review", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: signSession(key, "alice", time.Now().Add(time.Hour), pwFingerprint(hash))})
	req.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨站 POST 应 403，实际 %d", rec.Code)
	}
}

// ---------------------------------------------------------------- A1/A2 并发认证回归

func authTestHash(t *testing.T, pass string) string {
	t.Helper()
	b, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newAuthTestHandler(t *testing.T, users map[string]string, admins map[string]bool) (*Handler, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "users.json")
	if err := persistUsers(p, users, admins, nil, false); err != nil {
		t.Fatal(err)
	}
	return &Handler{
		authCfg: authConfig{
			Enabled:    true,
			Users:      users,
			Admins:     admins,
			SessionKey: []byte("0123456789abcdef0123456789abcdef"),
			UsersPath:  p,
		},
		auth: newAuthState(authConfig{}),
	}, p
}

func authPostJSON(t *testing.T, h *Handler, fn http.HandlerFunc, path, body, cookie string) int {
	t.Helper()
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "127.0.0.1:12345"
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	}
	rec := httptest.NewRecorder()
	fn(rec, r)
	return rec.Code
}

func readPersistedUsers(t *testing.T, p string) (map[string]string, map[string]bool) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Users  map[string]string `json:"users"`
		Admins []string          `json:"admins"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("users.json 损坏: %v", err)
	}
	admins := map[string]bool{}
	for _, n := range doc.Admins {
		admins[n] = true
	}
	return doc.Users, admins
}

// A1/A2：并发登录（无锁读）与管理员改密/增删用户/升降权（有锁写）同时跑，
// -race 下不得有数据竞争，也不能把 users.json 写坏或让内存与磁盘分叉。
func TestAuthUsersConcurrentLoginAndAdminWrites(t *testing.T) {
	adminHash := authTestHash(t, "adminpass")
	aliceHash := authTestHash(t, "alicepass")
	bobHash := authTestHash(t, "bobpass")
	h, usersPath := newAuthTestHandler(t,
		map[string]string{"admin": adminHash, "alice": aliceHash, "bob": bobHash},
		map[string]bool{"admin": true},
	)
	adminCookie := signSession(h.authCfg.SessionKey, "admin", time.Now().Add(time.Hour), pwFingerprint(adminHash))

	var wg sync.WaitGroup
	// 登录侧：反复读 Users map 做 bcrypt 比较，同时拿 Cookie 读 sessionUser
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				code := authPostJSON(t, h, h.handleLogin, "/api/login", `{"user":"alice","password":"alicepass"}`, "")
				if code != http.StatusOK {
					t.Errorf("并发登录失败: %d", code)
					return
				}
				_ = h.sessionUser(httptest.NewRequest("GET", "/api/auth/me", nil))
			}
		}()
	}
	// 管理员写侧：建/删用户、重置密码、升降权
	for g := 0; g < 3; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				name := fmt.Sprintf("u%d_%d", g, i)
				authPostJSON(t, h, h.handleAdminCreateUser, "/api/admin/users",
					fmt.Sprintf(`{"name":%q,"password":"pass12345","admin":false}`, name), adminCookie)
				authPostJSON(t, h, h.handleAdminResetPassword, "/api/admin/users/password",
					`{"name":"alice","password":"newalicepass"}`, adminCookie)
				authPostJSON(t, h, h.handleAdminSetRole, "/api/admin/users/role",
					fmt.Sprintf(`{"name":%q,"admin":true}`, name), adminCookie)
				authPostJSON(t, h, h.handleAdminDeleteUser, "/api/admin/users/delete",
					fmt.Sprintf(`{"name":%q}`, name), adminCookie)
			}
		}()
	}
	// 自助改密侧：与管理员写并发
	bobCookie := signSession(h.authCfg.SessionKey, "bob", time.Now().Add(time.Hour), pwFingerprint(bobHash))
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			authPostJSON(t, h, h.handleChangePassword, "/api/auth/password",
				`{"oldPassword":"bobpass","newPassword":"bobnewpass1"}`, bobCookie)
			authPostJSON(t, h, h.handleChangePassword, "/api/auth/password",
				`{"oldPassword":"bobnewpass1","newPassword":"bobpass"}`, bobCookie)
		}
	}()
	wg.Wait()

	// 落盘内容必须始终是合法 JSON，且与最后的内存快照一致
	h.auth.usersMu.Lock()
	memUsers := make(map[string]string, len(h.authCfg.Users))
	for k, v := range h.authCfg.Users {
		memUsers[k] = v
	}
	memAdmins := make(map[string]bool, len(h.authCfg.Admins))
	for k, v := range h.authCfg.Admins {
		memAdmins[k] = v
	}
	h.auth.usersMu.Unlock()
	diskUsers, diskAdmins := readPersistedUsers(t, usersPath)
	if len(memUsers) != len(diskUsers) {
		t.Fatalf("内存与磁盘用户数不一致: mem=%d disk=%d", len(memUsers), len(diskUsers))
	}
	for k, v := range memUsers {
		if diskUsers[k] != v {
			t.Fatalf("用户 %s 内存与磁盘哈希不一致", k)
		}
	}
	for k := range memAdmins {
		if !diskAdmins[k] {
			t.Fatalf("超管 %s 内存有而磁盘没有", k)
		}
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(usersPath), ".users.json.tmp-*"))
	if len(leftovers) != 0 {
		t.Fatalf("残留临时文件: %v", leftovers)
	}
}

// A2：persistUsers 并发调用不得用固定 .tmp 互相踩坏，也不留临时文件。
func TestPersistUsersConcurrentAtomic(t *testing.T) {
	p := filepath.Join(t.TempDir(), "users.json")
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				users := map[string]string{fmt.Sprintf("u%d_%d", g, i): "$2a$10$abcdefghijklmnopqrstuv"}
				if err := persistUsers(p, users, map[string]bool{}, nil, false); err != nil {
					t.Errorf("persistUsers: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	readPersistedUsers(t, p)
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".users.json.tmp-*"))
	if len(leftovers) != 0 {
		t.Fatalf("残留临时文件: %v", leftovers)
	}
}

// A2：落盘失败时内存必须回滚，不能出现内存已改、磁盘没改的分叉。
func TestCommitUsersRollbackOnWriteFailure(t *testing.T) {
	adminHash := authTestHash(t, "adminpass")
	h, p := newAuthTestHandler(t,
		map[string]string{"admin": adminHash}, map[string]bool{"admin": true})
	adminCookie := signSession(h.authCfg.SessionKey, "admin", time.Now().Add(time.Hour), pwFingerprint(adminHash))
	// 制造落盘失败：删掉 users.json 所在目录，CreateTemp 必然失败
	if err := os.RemoveAll(filepath.Dir(p)); err != nil {
		t.Fatal(err)
	}
	code := authPostJSON(t, h, h.handleAdminCreateUser, "/api/admin/users",
		`{"name":"newuser","password":"pass12345","admin":true}`, adminCookie)
	if code != http.StatusInternalServerError {
		t.Fatalf("落盘失败应返回 500，实际 %d", code)
	}
	h.auth.usersMu.Lock()
	_, exists := h.authCfg.Users["newuser"]
	isAdmin := h.authCfg.Admins["newuser"]
	h.auth.usersMu.Unlock()
	if exists || isAdmin {
		t.Fatal("落盘失败后内存仍被修改，未回滚")
	}
}

// ---------------------------------------------------------------- A3 启动兜底清理门控

// 有活实例持锁时，即使存在「已完成全部」引子，启动兜底也不能删人家的库与密码。
func TestMaybeCleanupOnStartBlockedByActiveDBLock(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "medreview.db")
	users := filepath.Join(dir, "users.json")
	for _, p := range []string{db, users} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := setSessionDone(db, true); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireSessionLock(db)
	if err != nil {
		t.Fatalf("第一实例应取得锁: %v", err)
	}
	if maybeCleanupOnStart(appConfig{dbPath: db, authFile: users}) {
		t.Fatal("第二个实例不应在活实例持锁时清理")
	}
	for _, p := range []string{db, users, markerPath(db)} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("活实例的文件被误删: %s", p)
		}
	}
	lock.Close()
	if !maybeCleanupOnStart(appConfig{dbPath: db, authFile: users}) {
		t.Fatal("无活实例持锁后应执行兜底清理")
	}
	for _, p := range []string{db, users, markerPath(db)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("兜底清理没删掉 %s", p)
		}
	}
}

// ---------------------------------------------------------------- A4 warmConc 锁

// onFinish 回调写 warmConc 与 startWarmup 读 warmConc 分属不同 goroutine，
// -race 下不得出现数据竞争。
func TestWarmConcConcurrentAccess(t *testing.T) {
	a := &app{}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if (g+i)%2 == 0 {
					a.setWarmConc(2)
				} else {
					a.setWarmConc(0)
				}
				a.warmMu.Lock()
				_ = a.warmConc
				a.warmMu.Unlock()
			}
		}()
	}
	wg.Wait()
}

// ---------------------------------------------------------------- A8/A9 控制台与公网开关

func TestStripNewlineKeepsPasswordSpaces(t *testing.T) {
	if got := stripNewline(" 中文 密码 \r\n"); got != " 中文 密码 " {
		t.Fatalf("只应去掉行尾换行，实际 %q", got)
	}
}

func TestEnforcePublicModeFlags(t *testing.T) {
	od, oq := enforcePublicModeFlags(false, true, true)
	if !od || !oq {
		t.Fatal("非公网模式不该改开关")
	}
	for _, in := range [][2]bool{{true, false}, {false, true}, {true, true}} {
		od, oq = enforcePublicModeFlags(true, in[0], in[1])
		if od || oq {
			t.Fatalf("-public 下应关闭 openDL/allowQueryToken，实际 %v/%v", od, oq)
		}
	}
}
