package main

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
)

// BUG-3 回归：订阅者缓冲满时不能静默丢增量，必须打标记并补一帧全量快照。
func TestBroadcastFullCompensation(t *testing.T) {
	h := NewHub()
	h.SetOnConnect(func() any {
		return map[string]any{"type": "snapshot", "sections": map[string]any{"totals": "v1"}}
	})
	sub := h.Subscribe()

	// 把消费者的通道塞满（模拟慢订阅者 / 手机切后台）
	for i := 0; i < cap(sub.ch); i++ {
		sub.ch <- []byte(`{"type":"dash","data":{}}`)
	}

	h.Broadcast("dash", map[string]any{"section": "totals", "data": "changed"})

	if !sub.NeedFull() {
		t.Fatal("缓冲满后需要全量重推的标记没有置位")
	}

	var found bool
	for len(sub.ch) > 0 {
		b := <-sub.ch
		var e event
		if json.Unmarshal(b, &e) != nil {
			continue
		}
		if e.Type == "init" {
			found = true
			raw, _ := json.Marshal(e.Data)
			if !strings.Contains(string(raw), "v1") {
				t.Fatalf("全量帧内容不对: %s", raw)
			}
		}
	}
	if !found {
		t.Fatal("缓冲满时没有补发 init 全量帧，dash 增量会永久丢失")
	}

	sub.AckFull()
	if sub.NeedFull() {
		t.Fatal("AckFull 后标记应清除")
	}
}

// 多个慢订阅者溢出时，全量快照只算一次（onConnect 可能要查库，不能逐订阅者重复算）。
func TestBroadcastFullSharedOnce(t *testing.T) {
	h := NewHub()
	var calls atomic.Int64
	h.SetOnConnect(func() any {
		calls.Add(1)
		return map[string]any{"type": "snapshot", "sections": map[string]any{}}
	})
	s1, s2 := h.Subscribe(), h.Subscribe()
	for _, s := range []*Subscription{s1, s2} {
		for i := 0; i < cap(s.ch); i++ {
			s.ch <- []byte(`{"type":"dash","data":{}}`)
		}
	}

	h.Broadcast("dash", map[string]any{"section": "totals"})

	if calls.Load() != 1 {
		t.Fatalf("onConnect 调用次数 = %d，期望 1", calls.Load())
	}
	if !s1.NeedFull() || !s2.NeedFull() {
		t.Fatal("两个慢订阅者都应被标记需要全量重推")
	}
}

// 正常消费速度下不应误触发补偿，也不应改写事件类型。
func TestBroadcastNoOverflow(t *testing.T) {
	h := NewHub()
	h.SetOnConnect(func() any {
		t.Fatal("未溢出时不应计算全量快照")
		return nil
	})
	sub := h.Subscribe()
	h.Broadcast("scan", map[string]any{"running": true})

	if sub.NeedFull() {
		t.Fatal("未溢出却被标记")
	}
	var e event
	if err := json.Unmarshal(<-sub.C(), &e); err != nil {
		t.Fatal(err)
	}
	if e.Type != "scan" {
		t.Fatalf("事件类型 = %q，期望 scan", e.Type)
	}
}

// 没有 onConnect 的 Hub（审阅页）溢出时按旧行为丢弃，但不能 panic 或阻塞。
func TestBroadcastWithoutOnConnect(t *testing.T) {
	h := NewHub()
	sub := h.Subscribe()
	for i := 0; i < cap(sub.ch); i++ {
		sub.ch <- []byte(`{"type":"scan","data":{}}`)
	}
	h.Broadcast("scan", map[string]any{"running": false})
	if !sub.NeedFull() {
		t.Fatal("无全量能力时也要标记，供调用方主动补偿")
	}
	if len(sub.ch) != cap(sub.ch) {
		t.Fatalf("无全量帧时通道长度应保持不变，实际 %d", len(sub.ch))
	}
}
