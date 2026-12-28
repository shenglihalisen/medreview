package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 角色系统（2026-12-29）：admin > operator > reviewer(默认) > viewer。
// 这里覆盖：默认值、路由表守卫、下载权限、users.json 往返、管理端改角色。

func roleTestHandler(t *testing.T, roles map[string]string) (*Handler, map[string]string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "users.json")
	users := map[string]string{
		"alice": "$2a$10$abcdefghijklmnopqrstuv", // admin
		"bob":   "$2a$10$abcdefghijklmnopqrstuv", // operator
		"carol": "$2a$10$abcdefghijklmnopqrstuv", // reviewer（默认）
		"dave":  "$2a$10$abcdefghijklmnopqrstuv", // viewer
	}
	admins := map[string]bool{"alice": true}
	h := &Handler{
		authCfg: authConfig{
			Enabled:    true,
			Users:      users,
			Admins:     admins,
			Roles:      roles,
			SessionKey: []byte("0123456789abcdef0123456789abcdef"),
			UsersPath:  p,
		},
		auth: newAuthState(authConfig{}),
	}
	return h, users
}

func roleCookie(h *Handler, user string) *http.Cookie {
	hash := h.authCfg.Users[user]
	return &http.Cookie{
		Name:  sessionCookie,
		Value: signSession(h.authCfg.SessionKey, user, time.Now().Add(time.Hour), pwFingerprint(hash)),
	}
}

func TestRoleOfDefaults(t *testing.T) {
	roles := map[string]string{"bob": roleOperator, "dave": roleViewer}
	h, _ := roleTestHandler(t, roles)
	cases := map[string]string{
		"alice": roleAdmin,
		"bob":   roleOperator,
		"carol": roleReviewer, // 未显式设置 → 默认 reviewer
		"dave":  roleViewer,
		"ghost": roleReviewer, // 未知用户 → 默认（实际不会走到）
	}
	for u, want := range cases {
		if got := h.roleOf(u); got != want {
			t.Errorf("roleOf(%q)=%q，期望 %q", u, got, want)
		}
	}
	// 超管即使被写进 roles 也恒为 admin
	h.authCfg.Roles["alice"] = roleViewer
	if got := h.roleOf("alice"); got != roleAdmin {
		t.Errorf("alice 是超管，roleOf 应为 admin，实际 %q", got)
	}
}

func TestRouteMinRoleEnforcement(t *testing.T) {
	roles := map[string]string{"bob": roleOperator, "dave": roleViewer}
	h, _ := roleTestHandler(t, roles)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	wrapped := h.authWrap(next)

	cases := []struct {
		user, method, path string
		want               int
	}{
		// viewer：只读，所有写操作被拒
		{"dave", "POST", "/api/review", 403},
		{"dave", "POST", "/api/review/batch", 403},
		{"dave", "POST", "/api/claim", 403},
		{"dave", "POST", "/api/dl-share", 403},
		{"dave", "POST", "/api/review/clear-folder", 403},
		// reviewer：能打标记，但不能清整夹/批量决策/改阈值
		{"carol", "POST", "/api/review", 200},
		{"carol", "POST", "/api/review/batch", 200},
		{"carol", "POST", "/api/claim", 200},
		{"carol", "POST", "/api/review/clear-folder", 403},
		{"carol", "POST", "/api/review/folder-decision", 403},
		{"carol", "POST", "/api/qc/thresholds", 403},
		// operator：可以做批量/阈值，但用户管理不在路由表（走 requireAdmin）
		{"bob", "POST", "/api/review/clear-folder", 200},
		{"bob", "POST", "/api/review/folder-decision", 200},
		{"bob", "POST", "/api/qc/thresholds", 200},
		// admin：全通
		{"alice", "POST", "/api/review/clear-folder", 200},
		// 只读接口 viewer 也能访问
		{"dave", "GET", "/api/status", 200},
		{"dave", "GET", "/api/media", 200},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.AddCookie(roleCookie(h, c.user))
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s %s: 期望 %d，实际 %d (%s)", c.user, c.method, c.path, c.want, rec.Code, rec.Body.String())
		}
	}
}

func TestCanDownloadByRole(t *testing.T) {
	roles := map[string]string{"bob": roleOperator, "dave": roleViewer}
	h, _ := roleTestHandler(t, roles)
	h.noToken = false
	for user, want := range map[string]bool{
		"alice": true,
		"bob":   true,
		"carol": true,
		"dave":  false, // viewer 只读，不给下载
	} {
		req := httptest.NewRequest("GET", "/api/zip", nil)
		req.AddCookie(roleCookie(h, user))
		if got := h.canDownload(req); got != want {
			t.Errorf("%s canDownload=%v，期望 %v", user, got, want)
		}
	}
	// 未登录且无口令 → 拒绝
	req := httptest.NewRequest("GET", "/api/zip", nil)
	if h.canDownload(req) {
		t.Fatal("未登录且无口令不应可下载")
	}
	// viewer 即使手上拿着正确的下载口令 cookie，也不能绕过只读角色
	h.setToken("abcd1234abcd1234abcd1234abcd1234")
	reqV := httptest.NewRequest("GET", "/api/zip", nil)
	reqV.AddCookie(roleCookie(h, "dave"))
	reqV.AddCookie(&http.Cookie{Name: "mr_dl", Value: h.tokenOf()})
	if h.canDownload(reqV) {
		t.Fatal("viewer 持下载口令仍不应可下载")
	}
}

func TestRolesPersistRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "users.json")
	users := map[string]string{
		"alice": "$2a$10$abcdefghijklmnopqrstuv",
		"bob":   "$2a$10$abcdefghijklmnopqrstuv",
		"dave":  "$2a$10$abcdefghijklmnopqrstuv",
		"eve":   "$2a$10$abcdefghijklmnopqrstuv",
	}
	admins := map[string]bool{"alice": true}
	roles := map[string]string{"bob": roleOperator, "dave": roleViewer, "alice": roleViewer}
	if err := persistUsers(p, users, admins, roles, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadAuthConfig("", p, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Roles["bob"] != roleOperator {
		t.Errorf("bob 角色应为 operator，实际 %q", cfg.Roles["bob"])
	}
	if cfg.Roles["dave"] != roleViewer {
		t.Errorf("dave 角色应为 viewer，实际 %q", cfg.Roles["dave"])
	}
	if _, ok := cfg.Roles["alice"]; ok {
		t.Error("超管 alice 的 roles 条目应被忽略（恒为 admin）")
	}
	if cfg.Roles["eve"] != "" {
		t.Errorf("eve 没有显式角色，roles 里不应有它：%q", cfg.Roles["eve"])
	}
	// 旧文件（无 roles 字段）向后兼容：不应报错，角色取默认 reviewer
	old := filepath.Join(t.TempDir(), "old.json")
	if err := os.WriteFile(old, []byte(`{"users":{"alice":"$2a$10$abcdefghijklmnopqrstuv"},"admins":["alice"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := loadAuthConfig("", old, "", "", "", false)
	if err != nil {
		t.Fatalf("旧格式 users.json 应能正常加载: %v", err)
	}
	if cfg2.Admins["alice"] != true || len(cfg2.Roles) != 0 {
		t.Errorf("旧格式解析异常: admins=%v roles=%v", cfg2.Admins, cfg2.Roles)
	}
}

func TestAdminSetRole(t *testing.T) {
	roles := map[string]string{"bob": roleOperator, "dave": roleViewer}
	h, _ := roleTestHandler(t, roles)
	post := func(body string) int {
		r := httptest.NewRequest("POST", "/api/admin/users/role", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(roleCookie(h, "alice"))
		rec := httptest.NewRecorder()
		h.handleAdminSetRole(rec, r)
		return rec.Code
	}

	// 设为 operator
	if code := post(`{"name":"carol","role":"operator"}`); code != 200 {
		t.Fatalf("设角色失败: %d", code)
	}
	if got := h.roleOf("carol"); got != roleOperator {
		t.Fatalf("carol 角色应为 operator，实际 %q", got)
	}
	// 设为 viewer
	if code := post(`{"name":"carol","role":"viewer"}`); code != 200 {
		t.Fatalf("设 viewer 失败: %d", code)
	}
	if got := h.roleOf("carol"); got != roleViewer {
		t.Fatalf("carol 角色应为 viewer，实际 %q", got)
	}
	// 设为 reviewer 是默认，应从 roles 里删掉
	if code := post(`{"name":"carol","role":"reviewer"}`); code != 200 {
		t.Fatalf("设 reviewer 失败: %d", code)
	}
	if got := h.roleOf("carol"); got != roleReviewer {
		t.Fatalf("carol 角色应为 reviewer，实际 %q", got)
	}
	if _, ok := h.authCfg.Roles["carol"]; ok {
		t.Error("reviewer 是默认角色，不应在 roles 里留条目")
	}
	// 最后一个超管不能降级（此时只有 alice 一个超管）
	if code := post(`{"name":"alice","role":"viewer"}`); code != 400 {
		t.Errorf("最后一个超管降级应 400，实际 %d", code)
	}
	// 非法角色值
	if code := post(`{"name":"carol","role":"superuser"}`); code != 400 {
		t.Errorf("非法角色应 400，实际 %d", code)
	}
	// 提成超管
	if code := post(`{"name":"bob","role":"admin"}`); code != 200 {
		t.Fatalf("设 admin 失败: %d", code)
	}
	if !h.isAdmin("bob") {
		t.Fatal("bob 应成为超管")
	}
	if _, ok := h.authCfg.Roles["bob"]; ok {
		t.Error("超管不应在 roles 里留条目")
	}
	// 旧接口 {name, admin:false} 兼容：撤超管（alice 仍是超管，允许）
	if code := post(`{"name":"bob","admin":false}`); code != 200 {
		t.Fatalf("旧接口撤超管失败: %d", code)
	}
	if h.isAdmin("bob") {
		t.Fatal("bob 应被撤销超管")
	}
	// bob 撤销后 alice 又是最后一个超管，仍不能降级
	if code := post(`{"name":"alice","role":"viewer"}`); code != 400 {
		t.Errorf("最后一个超管降级应 400，实际 %d", code)
	}
}

func TestAdminCreateUserWithRole(t *testing.T) {
	roles := map[string]string{"bob": roleOperator}
	h, _ := roleTestHandler(t, roles)
	r := httptest.NewRequest("POST", "/api/admin/users",
		strings.NewReader(`{"name":"frank","password":"password123","role":"viewer"}`))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(roleCookie(h, "alice"))
	rec := httptest.NewRecorder()
	h.handleAdminCreateUser(rec, r)
	if rec.Code != 200 {
		t.Fatalf("创建用户失败: %d %s", rec.Code, rec.Body.String())
	}
	if got := h.roleOf("frank"); got != roleViewer {
		t.Fatalf("frank 角色应为 viewer，实际 %q", got)
	}
	// 删掉用户时应把角色一起删掉
	r2 := httptest.NewRequest("POST", "/api/admin/users/delete", strings.NewReader(`{"name":"frank"}`))
	r2.Header.Set("Content-Type", "application/json")
	r2.AddCookie(roleCookie(h, "alice"))
	rec2 := httptest.NewRecorder()
	h.handleAdminDeleteUser(rec2, r2)
	if rec2.Code != 200 {
		t.Fatalf("删除用户失败: %d %s", rec2.Code, rec2.Body.String())
	}
	if _, ok := h.authCfg.Roles["frank"]; ok {
		t.Error("删除用户后 roles 里的条目应一并清掉")
	}
}

// 管理端列表要给出 role 字段，auth/me 也要带 role，前端才能做按钮守卫。
func TestRoleExposedInAPIs(t *testing.T) {
	roles := map[string]string{"bob": roleOperator, "dave": roleViewer}
	h, _ := roleTestHandler(t, roles)

	// /api/auth/me
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(roleCookie(h, "dave"))
	rec := httptest.NewRecorder()
	h.handleAuthMe(rec, req)
	var me map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me["role"] != roleViewer {
		t.Errorf("auth/me role 应为 viewer，实际 %v", me["role"])
	}

	// /api/admin/users
	req2 := httptest.NewRequest("GET", "/api/admin/users", nil)
	req2.AddCookie(roleCookie(h, "alice"))
	rec2 := httptest.NewRecorder()
	h.handleAdminUsers(rec2, req2)
	var out struct {
		Users []struct {
			Name string `json:"name"`
			Role string `json:"role"`
		} `json:"users"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"alice": roleAdmin, "bob": roleOperator, "carol": roleReviewer, "dave": roleViewer}
	for _, u := range out.Users {
		if want[u.Name] != u.Role {
			t.Errorf("admin/users %s 的 role=%q，期望 %q", u.Name, u.Role, want[u.Name])
		}
	}

	// /api/status 的角色解析：审阅页据此隐藏只读用户不可用的按钮
	req3 := httptest.NewRequest("GET", "/api/status", nil)
	req3.AddCookie(roleCookie(h, "dave"))
	if got := h.statusRole(req3); got != roleViewer {
		t.Errorf("statusRole 应为 viewer，实际 %q", got)
	}
	// 未启用认证时开放模式按 admin 处理
	h.authCfg.Enabled = false
	req4 := httptest.NewRequest("GET", "/api/status", nil)
	if got := h.statusRole(req4); got != roleAdmin {
		t.Errorf("开放模式 statusRole 应为 admin，实际 %q", got)
	}
}
