package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
