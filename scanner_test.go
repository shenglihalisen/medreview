package main

import (
	"image"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// BUG-1 回归：Start 必须等上一轮 run 真正退出才能启动新一轮。
// 这里用 runMu 模拟「上一轮还在跑」，验证 Start 会阻塞而不是直接返回。
func TestScannerStartWaitsForPreviousRun(t *testing.T) {
	s := newTestStore(t)
	sc := NewScanner(s.db, NewHub())
	dir := t.TempDir()

	sc.runMu.Lock() // 模拟旧 run 持有串行锁
	done := make(chan error, 1)
	go func() { done <- sc.Start(dir) }()

	select {
	case err := <-done:
		t.Fatalf("旧 run 还没退出，Start 就返回了（会并发写库）: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	sc.runMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start 失败: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("旧 run 退出后 Start 仍未返回（死锁）")
	}

	// 收尾：取消本轮并等它释放 runMu，避免 goroutine 泄漏到别的测试。
	sc.mu.Lock()
	if sc.cancel != nil {
		sc.cancel()
	}
	sc.mu.Unlock()
	sc.runMu.Lock()
	sc.runMu.Unlock()
}

// BUG-4 回归：同一 key 的多个持有者必须共用同一把锁；先释放的那个
// 不能把后来者还拿着的条目从 map 里删掉。
func TestImageKeyLocksRefcount(t *testing.T) {
	s := &ImageService{}
	k := "same-image-key"

	a := s.acquireKey(k) // 先手：持有 e.mu，refs=1
	gotB := make(chan *keyLockEntry, 1)
	allowBRelease := make(chan struct{})
	bDone := make(chan struct{})
	go func() {
		b := s.acquireKey(k) // refs++ 后阻塞在同一把 e.mu 上
		gotB <- b
		<-allowBRelease
		s.releaseKey(k, b)
		close(bDone)
	}()

	// 等 B 完成 refs++ 并卡在 e.mu 上（refs=2）。不能在持有 a 时直接等 gotB。
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.keyMu.Lock()
		refs := s.keyLocks[k].refs
		s.keyMu.Unlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("第二个请求没有进入等待，测试前提不成立")
		}
		time.Sleep(time.Millisecond)
	}

	// a 先释放，b 还在等锁 —— 条目必须仍在，且 b 拿到的还是同一把锁。
	s.releaseKey(k, a)
	s.keyMu.Lock()
	_, ok := s.keyLocks[k]
	s.keyMu.Unlock()
	if !ok {
		t.Fatal("引用计数未归零时条目被删除（旧实现的并发去重失效窗口）")
	}
	b := <-gotB
	if b != a {
		t.Fatal("后来者拿到了第二把锁，同一张图会重复解码")
	}
	close(allowBRelease)
	<-bDone

	s.keyMu.Lock()
	_, ok = s.keyLocks[k]
	s.keyMu.Unlock()
	if ok {
		t.Fatal("所有持有者释放后条目应被删除")
	}
}

// BUG-6 回归：零尺寸/负尺寸图不能触发除零、Inf 分配或 panic。
func TestAIGridCropsZeroSize(t *testing.T) {
	empty := image.NewRGBA(image.Rect(0, 0, 0, 0))
	if got := aiGridCrops(empty, 224); got != nil {
		t.Fatalf("零尺寸图应返回 nil，实际 %d 块", len(got))
	}
	if got := aiGridCrops(nil, 224); got != nil {
		t.Fatalf("nil 图应返回 nil，实际 %d 块", len(got))
	}
	normal := image.NewRGBA(image.Rect(0, 0, 16, 16))
	if got := aiGridCrops(normal, 0); got != nil {
		t.Fatalf("size=0 应返回 nil，实际 %d 块", len(got))
	}
	if got := aiGridCrops(normal, 224); len(got) != 9 {
		t.Fatalf("正常小图应放大后裁 9 块，实际 %d 块", len(got))
	}
	if _, _, err := aiScore(nil, empty); err == nil {
		t.Fatal("零尺寸图走 aiScore 应返回错误而不是崩在张量构造上")
	}
}

// F2-sec 回归：普通登录用户不能再枚举目录/改素材根；只有超管可以。
func TestRequireOperatorRejectsOrdinaryUser(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pwHash := "$2a$10$abcdefghijklmnopqrstuv"
	cfg := authConfig{
		Enabled:    true,
		SessionKey: key,
		Users:      map[string]string{"alice": pwHash, "root": pwHash},
		Admins:     map[string]bool{"root": true},
	}
	h := &Handler{authCfg: cfg, auth: newAuthState(cfg)}
	reqFor := func(user string) *http.Request {
		r := httptest.NewRequest("GET", "/api/browse", nil)
		r.RemoteAddr = "192.168.1.20:1234"
		r.AddCookie(&http.Cookie{
			Name:  sessionCookie,
			Value: signSession(key, user, time.Now().Add(time.Hour), pwFingerprint(pwHash)),
		})
		return r
	}

	rec := httptest.NewRecorder()
	if h.requireOperator(rec, reqFor("alice")) {
		t.Fatal("普通登录用户被当成操作员放行")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通用户应得到 403，实际 %d", rec.Code)
	}

	if !h.requireOperator(httptest.NewRecorder(), reqFor("root")) {
		t.Fatal("超管被拒绝")
	}

	// 路由包装同样生效（copy.go 不能改，只能在 api.go 绑定处包一层）。
	called := false
	wrapped := h.operatorOnly(func(http.ResponseWriter, *http.Request) { called = true })
	wrapped(httptest.NewRecorder(), reqFor("alice"))
	if called {
		t.Fatal("普通用户穿透了 operatorOnly 包装")
	}
	wrapped(httptest.NewRecorder(), reqFor("root"))
	if !called {
		t.Fatal("超管被 operatorOnly 误拦")
	}
}

// 敏感端点本身也必须拒绝普通用户（不能只靠路由包装）。
func TestSensitiveEndpointsRejectOrdinaryUser(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pwHash := "$2a$10$abcdefghijklmnopqrstuv"
	cfg := authConfig{
		Enabled:    true,
		SessionKey: key,
		Users:      map[string]string{"alice": pwHash},
		Admins:     map[string]bool{},
	}
	h := &Handler{authCfg: cfg, auth: newAuthState(cfg)}
	addCookie := func(r *http.Request) {
		r.RemoteAddr = "192.168.1.20:1234"
		r.AddCookie(&http.Cookie{
			Name:  sessionCookie,
			Value: signSession(key, "alice", time.Now().Add(time.Hour), pwFingerprint(pwHash)),
		})
	}

	rec := httptest.NewRecorder()
	browseReq := httptest.NewRequest("GET", "/api/browse?path=C%3A%5C", nil)
	addCookie(browseReq)
	h.handleBrowse(rec, browseReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("handleBrowse 对普通用户应返回 403，实际 %d", rec.Code)
	}

	scanReq := httptest.NewRequest("POST", "/api/scan", strings.NewReader(`{"root":"C:\\"}`))
	addCookie(scanReq)
	rec2 := httptest.NewRecorder()
	h.handleScan(rec2, scanReq)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("handleScan 对普通用户应返回 403，实际 %d", rec2.Code)
	}
}

// 本机无 auth 模式不能被越权修复破坏：本机直连与 -admin-token 仍放行。
func TestRequireOperatorNoAuthMode(t *testing.T) {
	h := &Handler{adminToken: "s3cret", allowRemoteAdmin: true}
	local := httptest.NewRequest("GET", "/api/browse", nil)
	local.RemoteAddr = "127.0.0.1:5555"
	if !h.requireOperator(httptest.NewRecorder(), local) {
		t.Fatal("本机无 auth 模式应放行")
	}

	remote := httptest.NewRequest("GET", "/api/browse", nil)
	remote.RemoteAddr = "10.0.0.9:5555"
	if h.requireOperator(httptest.NewRecorder(), remote) {
		t.Fatal("远端无口令不应放行")
	}
	remote.Header.Set("Authorization", "Bearer s3cret")
	if !h.requireOperator(httptest.NewRecorder(), remote) {
		t.Fatal("带正确 -admin-token 的远端应放行")
	}
}

// F5-sec 回归：日志口令打掩码，但完整口令仍保留给控制台/urls.txt（设计意图）。
func TestMaskToken(t *testing.T) {
	if got := maskToken("b8ca1234567890123456"); got != "b8ca************" {
		t.Fatalf("掩码结果 = %q", got)
	}
	if got := maskToken("abc"); got != "***" {
		t.Fatalf("短口令掩码结果 = %q", got)
	}
}
