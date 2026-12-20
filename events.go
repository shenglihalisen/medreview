package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type event struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// Subscription 一个 SSE 订阅者。
//
// missed 标记「曾经因为缓冲满丢过增量」。Broadcast 在丢增量时会立刻补一帧
// onConnect() 全量快照（与建连首帧同型，前端已支持覆盖式重推）；这个标记额外
// 提供状态查询，调用方也可以在适宜时机主动 re-GET 兜底。
type Subscription struct {
	id     int
	ch     chan []byte
	missed atomic.Bool
}

// C 返回只读事件通道（ServeHTTP 用）。
func (s *Subscription) C() <-chan []byte { return s.ch }

// NeedFull 报告该订阅者是否丢过增量、需要全量重推。
func (s *Subscription) NeedFull() bool { return s.missed.Load() }

// AckFull 由调用方在全量补偿完成后清除标记。
func (s *Subscription) AckFull() { s.missed.Store(false) }

// Hub 向所有在线页面广播事件（扫描进度、他人审阅结论、认领变化）。
type Hub struct {
	mu   sync.Mutex
	next int
	subs map[int]*Subscription
	// onConnect 建连时调用一次，返回首帧要下发的内容（可以是 nil）。
	// 仪表盘靠它在 SSE 建好的那一瞬间就拿到全量快照，不必先 GET 一次 /api/dashboard ——
	// 这样"连上即完整"，中间不会出现一帧空白或数字对不上的空窗。
	// 审阅页不需要首帧，返回 nil 即可。
	onConnect func() any
}

func NewHub() *Hub {
	return &Hub{subs: map[int]*Subscription{}}
}

// SetOnConnect 注册建连回调（只能设一次，重复调用直接忽略 —— 它在服务启动期
// 由装配代码调用一次，不该被运行期误改）。
func (h *Hub) SetOnConnect(f func() any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.onConnect == nil {
		h.onConnect = f
	}
}

func (h *Hub) Broadcast(typ string, data any) {
	b, err := json.Marshal(event{Type: typ, Data: data})
	if err != nil {
		return
	}
	h.mu.Lock()
	subs := make([]*Subscription, 0, len(h.subs))
	for _, s := range h.subs {
		subs = append(subs, s)
	}
	onConnect := h.onConnect
	h.mu.Unlock()

	// 全量快照只为「真有订阅者溢出」计算一次，多个慢订阅者共用同一帧。
	var full []byte
	fullReady := false
	for _, s := range subs {
		select {
		case s.ch <- b:
		default:
			// BUG-3：不再静默丢增量。标记需要全量，并立刻用 init 帧顶替，
			// 前端（admin.html）对 init 是覆盖式重推，慢订阅者不会永久停在旧数字上。
			s.missed.Store(true)
			if !fullReady {
				fullReady = true
				if onConnect != nil {
					if v := onConnect(); v != nil {
						full, _ = json.Marshal(event{Type: "init", Data: v})
					}
				}
			}
			if full != nil {
				// 缓冲已满：丢掉队首最旧的一条给全量帧腾位置。
				select {
				case <-s.ch:
				default:
				}
				select {
				case s.ch <- full:
				default:
				}
			}
		}
	}
}

// Subscribe 供调用方新建订阅并拿到状态查询句柄（NeedFull/AckFull）。
func (h *Hub) Subscribe() *Subscription {
	return h.subscribe()
}

func (h *Hub) subscribe() *Subscription {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	id := h.next
	s := &Subscription{id: id, ch: make(chan []byte, 32)}
	h.subs[id] = s
	return s
}

func (h *Hub) unsubscribe(id int) {
	h.mu.Lock()
	delete(h.subs, id)
	h.mu.Unlock()
}

// writeSSE 按 data 帧格式把若干片段写到 SSE 响应；任一段写入失败即返回 error，
// 调用方据此退出订阅循环，避免客户端断开后还在空转。分片写保持既有协议不变。
func writeSSE(w http.ResponseWriter, parts ...[]byte) error {
	for _, p := range parts {
		if _, err := w.Write(p); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	sub := h.subscribe()
	ch := sub.ch
	defer h.unsubscribe(sub.id)

	// 首帧在注册订阅**之后**算：这样从"开始算"到"能收事件"之间发生的任何变化
	// 都不会漏掉。顺序反过来的话，那段时间里的变更既不在首帧里、也没被订阅到，
	// 页面就会一直停在旧数字上，直到下一次该区块变化才纠正过来。
	var first []byte
	if h.onConnect != nil {
		if v := h.onConnect(); v != nil {
			first, _ = json.Marshal(event{Type: "init", Data: v})
		}
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	if first != nil {
		if err := writeSSE(w, []byte("data: "), first, []byte("\n\n")); err != nil {
			log.Printf("SSE 首帧写入失败，结束订阅: %v", err)
			return
		}
		flusher.Flush()
	}

	tick := make(chan struct{}, 1)
	go func() {
		// 心跳，防止中间层掐掉空闲连接
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(25 * time.Second):
				select {
				case tick <- struct{}{}:
				default:
				}
			}
		}
	}()

	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			if err := writeSSE(w, []byte("data: "), b, []byte("\n\n")); err != nil {
				log.Printf("SSE 事件写入失败，结束订阅: %v", err)
				return
			}
			flusher.Flush()
		case <-tick:
			if err := writeSSE(w, []byte(": ping\n\n")); err != nil {
				log.Printf("SSE 心跳写入失败，结束订阅: %v", err)
				return
			}
			flusher.Flush()
		}
	}
}
