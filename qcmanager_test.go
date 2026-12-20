package main

import (
	"context"
	"testing"
	"time"

	"medreview/qc"
)

// qcmanager.go 里最复杂的一段是 pending + epoch 的跨轮次收尾：
// Cancel 只把 epoch 往前推，旧轮次的 goroutine 收尾时凭自己捕获的 ep 判断
// "这条标记是不是我打的"，是才删。这样旧轮就不会抹掉新一轮刚打的标记，
// 否则表现为"重新扫完有几张图就是没检测"（重复排队被旧标记挡住）。
//
// 这里用隔离的测试 sqlite（newTestStore）当 mock store —— store 是具体类型，
// 没法塞接口假件；测试库在 t.TempDir 里，不碰真实素材库。svc 故意用空 ffmpeg：
// RunMedia 立即返回 nil，不依赖真实 ffmpeg/ORT。

// newTestQCManager 造一个不依赖真实转码工具的 QCManager。
// sem 容量 1，方便测试用"占住信号量"的办法把 runAll 钉在打完标记之后、选路之前。
func newTestQCManager(t *testing.T) *QCManager {
	t.Helper()
	st := newTestStore(t)
	parent, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &QCManager{
		svc:       qc.NewQCService("", "", t.TempDir()),
		store:     st,
		parent:    parent,
		cancelAll: cancel,
		sem:       make(chan struct{}, 1),
		pending:   make(map[int64]uint64),
	}
}

// currentEpoch 读 epoch 必须走 pendMu —— 生产代码 Cancel() 是在 pendMu 下写的，
// -race 下不能裸读。
func currentEpoch(m *QCManager) uint64 {
	m.pendMu.Lock()
	defer m.pendMu.Unlock()
	return m.epoch
}

// pendingOf 安全读单条标记。
func pendingOf(m *QCManager, id int64) (uint64, bool) {
	m.pendMu.Lock()
	defer m.pendMu.Unlock()
	v, ok := m.pending[id]
	return v, ok
}

// waitPending 等到 pending[id] == want（带超时，避免测试自身死等）。
func waitPending(t *testing.T, m *QCManager, id int64, want uint64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if v, ok := pendingOf(m, id); ok && v == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	v, ok := pendingOf(m, id)
	t.Fatalf("等 pending[%d]==%d 超时，实际 (%d, %v)", id, want, v, ok)
}

func waitDone(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s 超时未退出（可能有 goroutine 泄漏）", what)
	}
}

// 核心回归：旧轮次被 Cancel 后，它的收尾绝不能删掉新一轮刚打的标记。
//
// 复现手法：占住唯一的 sem 令牌，让第一轮 runAll 打完 pending[f.ID]=ep0 后
// 卡在选路处；Cancel 推进 epoch；第二轮 runAll 覆盖成 ep1；此时才放第一轮
// 收尾（它携带 ep0）。若 epoch 守卫写错（比如只看 key 存不存在就 delete，
// 或者 Cancel 里重建了 pending map），这里就会把 ep1 抹掉。
func TestQCCancelEpochGuardOnPendingCleanup(t *testing.T) {
	m := newTestQCManager(t)
	m.sem <- struct{}{} // 占住令牌：两轮 runAll 都会停在"已打标记、未拿到 sem"处
	f := FileItem{ID: 42, Name: "a.jpg", RelPath: "a.jpg", Kind: kindImage, Size: 1, MTime: 1}

	ep0 := currentEpoch(m)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		m.runAll(ctx1, []FileItem{f}, nil)
	}()
	waitPending(t, m, f.ID, ep0)

	// 换根目录 / 重新扫描：Cancel 推进轮次号。
	m.Cancel()
	ep1 := currentEpoch(m)
	if ep1 != ep0+1 {
		t.Fatalf("Cancel 后 epoch 应 +1：got %d want %d", ep1, ep0+1)
	}

	// 注意：ctx1 刻意不从 m.parent 派生。真实场景里 Cancel 会连 ctx 一起取消，
	// 这里显式延后取消，是为了把"旧收尾发生在新标记之后"这个危险窗口钉死。
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		m.runAll(ctx2, []FileItem{f}, nil)
	}()
	// 新一轮必须能覆盖上一轮的残留标记（注释里说的"跨轮次的旧标记直接覆盖掉"）。
	waitPending(t, m, f.ID, ep1)

	// 旧轮此刻才收尾：它捕获的是 ep0，看到新值是 ep1，必须放手。
	cancel1()
	waitDone(t, done1, "旧轮 runAll")
	if v, ok := pendingOf(m, f.ID); !ok || v != ep1 {
		t.Fatalf("旧轮收尾误删/改写了新轮标记：pending[%d]=(%d,%v) want %d", f.ID, v, ok, ep1)
	}

	// 新轮正常收尾：只删自己那轮打的标记。
	cancel2()
	waitDone(t, done2, "新轮 runAll")
	m.pendMu.Lock()
	n := len(m.pending)
	m.pendMu.Unlock()
	if n != 0 {
		t.Fatalf("新轮收尾后 pending 应清空，实际还剩 %d 条", n)
	}

	<-m.sem // 归还测试占住的令牌
}

// Cancel 只推 epoch，绝不重建 pending map（注释里明确警告过的坑）。
func TestQCCancelKeepsPendingMapAndRebuildsParent(t *testing.T) {
	m := newTestQCManager(t)
	m.pendMu.Lock()
	m.pending[7] = 3
	m.pendMu.Unlock()
	before := currentEpoch(m)

	m.Cancel()
	if got := currentEpoch(m); got != before+1 {
		t.Fatalf("epoch 没递增：got %d want %d", got, before+1)
	}
	if v, ok := pendingOf(m, 7); !ok || v != 3 {
		t.Fatalf("Cancel 不该重建 pending map：pending[7]=(%d,%v)", v, ok)
	}
	// 重建后的 parent 必须能派生出有效 context（后续 WarmFolder 要用）。
	m.mu.Lock()
	ctx, cancel := context.WithCancel(m.parent)
	m.mu.Unlock()
	defer cancel()
	if ctx.Err() != nil {
		t.Fatal("Cancel 重建出的 parent 已失效")
	}
}

// 同一轮内重复排队要被 pending 挡住：第二轮 runAll 应立即返回，
// 而不是也卡在 sem 上（那正是"快速翻目录重复解码"的病根）。
func TestQCRunAllPendingDedupWithinEpoch(t *testing.T) {
	m := newTestQCManager(t)
	m.sem <- struct{}{}
	f := FileItem{ID: 9, Name: "b.jpg", RelPath: "b.jpg", Kind: kindImage, Size: 1, MTime: 1}
	ep := currentEpoch(m)

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		m.runAll(ctx1, []FileItem{f}, nil)
	}()
	waitPending(t, m, f.ID, ep)

	// 同一轮再排一次：应命中 pending 直接 continue，不阻塞在令牌上。
	second := make(chan struct{})
	go func() {
		defer close(second)
		m.runAll(context.Background(), []FileItem{f}, nil)
	}()
	waitDone(t, second, "同轮重复 runAll")

	cancel1()
	waitDone(t, done1, "首轮 runAll")
	<-m.sem
}
