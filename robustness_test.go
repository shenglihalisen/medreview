package main

import (
	"image"
	"image/color"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 代码审查里发现的边界条件，固化成回归测试：
//  1. 空目录扫描正常完成（scanner.Start）
//  2. 超大图走 aiGridCrops 九块取样不 OOM（用逻辑大图 mock，零像素分配）
//  3. 中文 / 空格 / emoji 文件名的 absPath 正确性
//  4. requireOperator 在无 auth / 有 auth 普通用户 / 超管下的更多组合

// ---- 1. 空目录扫描 ----

func TestScannerEmptyDirCompletes(t *testing.T) {
	st := newTestStore(t)
	sc := NewScanner(st.db, NewHub())
	dir := t.TempDir() // 真空目录

	if err := sc.Start(dir); err != nil {
		t.Fatalf("空目录 Start 失败: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		p := sc.Progress()
		if !p.Running && p.EndedAt > 0 {
			if p.Error != "" {
				t.Fatalf("空目录扫描不该报错，实际: %s", p.Error)
			}
			if p.Files != 0 {
				t.Fatalf("空目录不该扫出文件，实际 %d", p.Files)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("空目录扫描超时未完成（Start 后进度一直没结束）")
}

// ---- 2. 超大图九块取样不 OOM ----

// hugeImage 是一个"逻辑上巨大"的 image.Image：Bounds 报 30000×20000，
// At() 现算颜色，不分配 2.4GB 像素缓冲。旧版 aiGridCrops 先把整图铺平，
// 遇到这种尺寸直接 OOM；现在只取 9 个 224 块，应该轻松通过。
type hugeImage struct{ w, h int }

func (im hugeImage) ColorModel() color.Model { return color.RGBAModel }
func (im hugeImage) Bounds() image.Rectangle { return image.Rect(0, 0, im.w, im.h) }
func (im hugeImage) At(x, y int) color.Color {
	return color.RGBA{R: uint8(x >> 4), G: uint8(y >> 4), B: 77, A: 255}
}

func TestAIGridCropsHugeImageNoOOM(t *testing.T) {
	const size = 224
	crops := aiGridCrops(hugeImage{w: 30000, h: 20000}, size)
	if len(crops) != 9 {
		t.Fatalf("超大图应裁出 9 块，实际 %d", len(crops))
	}
	wantLen := 3 * size * size
	for i, c := range crops {
		if len(c) != wantLen {
			t.Fatalf("第 %d 块长度 %d，want %d", i, len(c), wantLen)
		}
		for j, v := range c {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				t.Fatalf("第 %d 块第 %d 个采样值异常: %v", i, j, v)
			}
		}
	}
}

// ---- 3. 特殊字符文件名的 absPath ----

func TestAbsPathSpecialCharacters(t *testing.T) {
	st := newTestStore(t)
	root := st.Root()
	names := []string{
		"中文 空格 (1).jpg",
		"emoji 😀 test.jpg",
		"a b  c.jpg",
		"测试-文件_特殊字符.jpg",
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range names {
		want := filepath.Join(root, name)
		if got := st.absPath(name); got != want {
			t.Fatalf("absPath(%q) = %q, want %q", name, got, want)
		}
	}

	// 子目录同样带特殊字符（逐级 EvalSymlinks 检查不能把 UTF-8 路径判成越界）。
	sub := "子 目录 😀"
	subFile := "照片 - 测试.jpg"
	if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, sub, subFile), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(sub, subFile)
	want := filepath.Join(root, sub, subFile)
	if got := st.absPath(rel); got != want {
		t.Fatalf("absPath(子目录特殊字符) = %q, want %q", got, want)
	}

	// 防穿越语义不能被特殊字符绕开。
	if got := st.absPath(filepath.Join("..", "outside.jpg")); got != root {
		t.Fatalf("越界路径应退化为 root，实际 %q", got)
	}
}

// ---- 4. requireOperator 更多组合 ----

func TestRequireOperatorCombinations(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pwHash := "$2a$10$abcdefghijklmnopqrstuv"
	const token = "s3cret"

	tests := []struct {
		name        string
		auth        bool
		admins      map[string]bool
		allowRemote bool
		adminToken  string
		remote      string
		user        string // 非空则带上该用户的会话 Cookie
		bearer      string
		want        bool
	}{
		{"无auth-本机IPv4", false, nil, false, "", "127.0.0.1:5555", "", "", true},
		{"无auth-本机IPv6", false, nil, false, "", "[::1]:5555", "", "", true},
		{"无auth-远端无口令", false, nil, false, "", "10.0.0.9:5555", "", "", false},
		{"无auth-远端带正确口令", false, nil, true, token, "10.0.0.9:5555", "", token, true},
		{"无auth-远端带错误口令", false, nil, true, token, "10.0.0.9:5555", "", "wrong", false},
		{"有auth-普通用户远端", true, map[string]bool{"root": true}, false, "", "10.0.0.9:5555", "alice", "", false},
		{"有auth-超管远端", true, map[string]bool{"root": true}, false, "", "10.0.0.9:5555", "root", "", true},
		{"有auth-普通用户带管理口令", true, map[string]bool{"root": true}, true, token, "10.0.0.9:5555", "alice", token, true},
		{"有auth-无会话远端", true, map[string]bool{"root": true}, false, "", "10.0.0.9:5555", "", "", false},
		{"有auth-本机未登录", true, map[string]bool{"root": true}, false, "", "127.0.0.1:5555", "", "", false},
		{"有auth-超管本机", true, map[string]bool{"root": true}, false, "", "127.0.0.1:5555", "root", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := authConfig{
				Enabled:    tc.auth,
				SessionKey: key,
				Users:      map[string]string{"alice": pwHash, "root": pwHash},
				Admins:     tc.admins,
			}
			h := &Handler{
				authCfg:          cfg,
				auth:             newAuthState(cfg),
				allowRemoteAdmin: tc.allowRemote,
				adminToken:       tc.adminToken,
			}
			r := httptest.NewRequest(http.MethodGet, "/api/browse", nil)
			r.RemoteAddr = tc.remote
			if tc.user != "" {
				r.AddCookie(&http.Cookie{
					Name:  sessionCookie,
					Value: signSession(key, tc.user, time.Now().Add(time.Hour), pwFingerprint(pwHash)),
				})
			}
			if tc.bearer != "" {
				r.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			rec := httptest.NewRecorder()
			if got := h.requireOperator(rec, r); got != tc.want {
				t.Fatalf("requireOperator = %v, want %v (code=%d)", got, tc.want, rec.Code)
			}
			if !tc.want && rec.Code != http.StatusForbidden {
				t.Fatalf("拒绝时应返回 403，实际 %d", rec.Code)
			}
		})
	}
}

// operatorOnly 包装在无 auth 模式下同样生效：远端无口令拦截、带口令放行。
func TestOperatorOnlyNoAuthRemote(t *testing.T) {
	h := &Handler{adminToken: "s3cret", allowRemoteAdmin: true}
	called := false
	wrapped := h.operatorOnly(func(http.ResponseWriter, *http.Request) { called = true })

	remote := httptest.NewRequest(http.MethodGet, "/api/browse", nil)
	remote.RemoteAddr = "10.0.0.9:5555"
	wrapped(httptest.NewRecorder(), remote)
	if called {
		t.Fatal("无 auth 远端无口令不该穿透 operatorOnly")
	}
	remote.Header.Set("Authorization", "Bearer s3cret")
	wrapped(httptest.NewRecorder(), remote)
	if !called {
		t.Fatal("带正确 -admin-token 的远端应穿透 operatorOnly")
	}
}
