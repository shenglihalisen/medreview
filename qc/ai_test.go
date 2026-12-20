package qc

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// AI 检测器是外部进程（qcai.exe），这里只测"降级路径"——
// 真实推理需要 dll+模型，放在集成测试里，不塞进单元测试。

func TestNewAIDetectorRejectsEmptyPaths(t *testing.T) {
	if _, err := NewAIDetector("", "", 1); err == nil {
		t.Fatal("三个路径全空时应报错")
	}
	if _, err := NewAIDetector("only.exe", "", 1); err == nil {
		t.Fatal("缺 model/dll 时应报错")
	}
}

func TestNewAIDetectorRejectsMissingFiles(t *testing.T) {
	if _, err := NewAIDetector("nope.onnx", "nope.dll", 1); err == nil {
		t.Fatal("文件不存在时应报错，而不是返回可用检测器")
	}
}

func TestNewAIDetectorRejectsEmptyFile(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "qcai.exe")
	mdl := filepath.Join(dir, "m.onnx")
	dll := filepath.Join(dir, "o.dll")
	for _, p := range []string{exe, mdl, dll} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewAIDetector(mdl, dll, 1); err == nil {
		t.Fatal("空文件应被拒绝")
	}
}

func TestNilAIDetectorScoreFile(t *testing.T) {
	var a *AIDetector
	if _, _, err := a.ScoreFile("whatever.jpg"); err == nil {
		t.Fatal("nil 检测器必须返回错误，调用方据此留痕跳过")
	}
}

// FlagAISuspect 必须落在问题掩码里，且不与其它位冲突。
func TestFlagAISuspectBit(t *testing.T) {
	if FlagAISuspect != 1<<8 {
		t.Fatalf("FlagAISuspect = %d, want %d", FlagAISuspect, 1<<8)
	}
	if FlagIssueMask&FlagAISuspect == 0 {
		t.Fatal("AI 怀疑应算质量问题（否则筛选看不到）")
	}
	for _, other := range []int{FlagDup, FlagCorrupted, FlagBlank, FlagLensDirt, FlagBlur, FlagExposure, FlagNoise, FlagShake} {
		if FlagAISuspect == other {
			t.Fatalf("FlagAISuspect 与已有位冲突: %d", other)
		}
	}
}

// 默认阈值必须落在 spec 范围内，否则前端滑块一打开就被钳到边界。
func TestAIThresholdsWithinSpec(t *testing.T) {
	th := DefaultThresholds()
	specs := ThresholdSpecs()
	for _, kv := range []struct {
		name string
		v    float64
	}{{"aiBlur", th.AIBlur}, {"aiNoise", th.AINoise}, {"aiDirt", th.AIDirt}} {
		sp, ok := specs[kv.name]
		if !ok {
			t.Fatalf("%s 缺少 spec", kv.name)
		}
		if kv.v < sp.Min || kv.v > sp.Max {
			t.Fatalf("%s=%v 超出 [%v,%v]", kv.name, kv.v, sp.Min, sp.Max)
		}
	}
	if th != ClampThresholds(th) {
		t.Fatal("默认阈值经过 Clamp 后不应变化")
	}
}

// 换模型必须让旧 QC 结果失效：版本号要跟着模型指纹变。
func TestVersionForAITracksModelHash(t *testing.T) {
	th := DefaultThresholds()
	a := VersionForAI(th, true, "aaaa1111")
	b := VersionForAI(th, true, "bbbb2222")
	if a == b {
		t.Fatal("换模型后 qc_version 不变 —— 旧结果会被当成有效复用")
	}
	if a < 1_000_000_001 || a > 2_000_000_000 {
		t.Fatalf("AI 版版本号 %d 落在预期区间 [1e9+1, 2e9) 之外", a)
	}
	// 关闭 AI 时必须与旧版逐字节一致（默认用户零影响）
	if got := VersionForAI(th, false, "aaaa1111"); got != VersionFor(th) {
		t.Fatalf("关闭 AI 时版本号应等于 VersionFor，得到 %d vs %d", got, VersionFor(th))
	}
}

// ---------- 进程池借还 / retire / Close 竞态 ----------
//
// 这些测试用 mock worker，不依赖真实 ORT DLL + 模型：
//   - in 是内存 buffer（ScoreFile 写路径用）；
//   - out 是反复吐同一条 JSON 应答的 reader（可多次借用）；
//   - cmd 是一个真实启动的 ping 子进程，只为让 kill() 有 Process 可杀，
//     用 ProcessState 是否为 nil 断言"kill 真的发生了"。

type fakeWriteCloser struct{ bytes.Buffer }

func (w *fakeWriteCloser) Close() error { return nil }

// repeatingReply 让一个 mock worker 能连续应答多次（池借还测试要复用同一进程）。
type repeatingReply struct {
	data []byte
	off  int
}

func (r *repeatingReply) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	if r.off >= len(r.data) {
		r.off = 0
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func newFakeAIProc(t *testing.T, reply string) *aiProc {
	t.Helper()
	cmd := exec.Command("ping", "-n", "30", "127.0.0.1")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Skipf("本机无法启动测试用假进程(ping): %v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil { // 测试结束还没被 kill 的，兜底收掉
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return &aiProc{
		cmd: cmd,
		in:  &fakeWriteCloser{},
		out: bufio.NewReader(&repeatingReply{data: []byte(reply + "\n")}),
	}
}

const fakeAIReply = `{"scores":{"blur":0.1,"noise":0.2,"dirt":0.3},"patches":9}`

// 池借还：借出 N 个、归还、再借。归还后池容量必须不缩水，进程被复用。
func TestAIDetectorPoolBorrowReturnReuse(t *testing.T) {
	a := &AIDetector{pool: make(chan *aiProc, 2), done: make(chan struct{})}
	a.pool <- newFakeAIProc(t, fakeAIReply)
	a.pool <- newFakeAIProc(t, fakeAIReply)
	t.Cleanup(a.Close)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc, patches, err := a.ScoreFile("x.jpg")
			if err != nil {
				errs <- err
				return
			}
			if patches != 9 || math.Abs(sc.Blur-0.1) > 1e-9 ||
				math.Abs(sc.Noise-0.2) > 1e-9 || math.Abs(sc.Dirt-0.3) > 1e-9 {
				errs <- fmt.Errorf("分数解析不对: %+v patches=%d", sc, patches)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := len(a.pool); got != 2 {
		t.Fatalf("两路借出并归还后池应回到 2，实际 %d", got)
	}
	// 再借一次：复用归还的进程，仍应成功且池容量不变。
	if _, _, err := a.ScoreFile("y.jpg"); err != nil {
		t.Fatalf("复用归还的进程失败: %v", err)
	}
	if got := len(a.pool); got != 2 {
		t.Fatalf("再次借还后池容量应为 2，实际 %d", got)
	}
}

// closed 状态下归还必须走 kill，而不是放回池（BUG-8 的核心断言）。
func TestAIDetectorPutAfterCloseKills(t *testing.T) {
	a := &AIDetector{pool: make(chan *aiProc, 1), done: make(chan struct{})}
	a.Close()
	p := newFakeAIProc(t, "")
	a.put(p)
	if got := len(a.pool); got != 0 {
		t.Fatalf("closed 后归还的进程不能留在池里，实际 %d", got)
	}
	if p.cmd.ProcessState == nil {
		t.Fatal("closed 后归还的进程应被 kill（ProcessState 未置位）")
	}
}

// closed 状态下 retire：杀掉坏进程，且不得补新进程。
func TestAIDetectorRetireWhenClosedKillsWithoutRefill(t *testing.T) {
	a := &AIDetector{pool: make(chan *aiProc, 1), done: make(chan struct{})}
	a.Close()
	p := newFakeAIProc(t, "")
	a.retire(p)
	if p.cmd.ProcessState == nil {
		t.Fatal("retire 应杀掉坏进程（ProcessState 未置位）")
	}
	if got := len(a.pool); got != 0 {
		t.Fatalf("closed 后 retire 不得补新进程，实际 %d", got)
	}
}

// Close 与 ScoreFile 并发：不能死锁、不能 panic、-race 下不能有数据竞争。
func TestAIDetectorCloseConcurrentScoreFile(t *testing.T) {
	a := &AIDetector{pool: make(chan *aiProc, 4), done: make(chan struct{})}
	for i := 0; i < 4; i++ {
		a.pool <- newFakeAIProc(t, fakeAIReply)
	}

	const n = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, _ = a.ScoreFile("x.jpg")
		}()
	}
	close(start)
	a.Close() // 与 ScoreFile 并发

	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Close 与 ScoreFile 并发时死锁")
	}
	if !a.closed.Load() {
		t.Fatal("Close 后 closed 未置位")
	}
	if got := len(a.pool); got != 0 {
		t.Fatalf("Close 后池应排空，实际 %d", got)
	}
	a.Close() // 可重复调用
}

// Close 之后 ScoreFile 必须立即返回错误，而不是傻等 30s 抢池。
func TestAIDetectorScoreFileAfterCloseFailsFast(t *testing.T) {
	a := &AIDetector{pool: make(chan *aiProc, 1), done: make(chan struct{})}
	a.Close()
	begin := time.Now()
	if _, _, err := a.ScoreFile("x.jpg"); err == nil {
		t.Fatal("closed 后 ScoreFile 应返回错误")
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("closed 后 ScoreFile 应立即返回，实际耗时 %v", elapsed)
	}
}
