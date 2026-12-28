package main

// 公网模式的内置认证（2026-11-03）
//
// 背景：medreview 的审阅接口本来就没有鉴权（能看图才能标记），这在局域网里
// 是产品特性，挂到公网就是灾难。这个文件提供一个"够用且不复杂"的认证层：
//
//   - 账号：启动参数 -auth user:pass（单账号），或 -auth-file users.json（多账号，bcrypt）
//   - 会话：HMAC-SHA256 签名的 Cookie（HttpOnly / SameSite=Lax / 可选 Secure）
//   - 防护：登录失败按 IP 限流；写操作校验 Origin（CSRF 兜底）
//   - 审计：JSONL 追加到 -audit-log（时间/IP/用户/动作/结果）
//
// 刻意不做的事：不引入 OAuth / 用户管理界面 / 密码找回。要这些请上反向代理
// （Authelia、OAuth2-Proxy），本层只保证"直接暴露端口也不至于裸奔"。

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	sessionCookie  = "mr_sess"
	sessionTTL     = 12 * time.Hour
	loginMaxFail   = 5                // 15 分钟窗口内最多失败次数
	loginWindow    = 15 * time.Minute //
	maxFailKeys    = 10000            // fails map 容量上限：防攻击者用随机 IP 把内存撑爆
	failSweepEvery = 256              // 每记录这么多次失败做一次全表过期清理（摊薄开销）
	// trustedProxyEnv 允许不改代码就显式开启反代信任：逗号分隔的 CIDR / 单个 IP。
	// 例：MEDREVIEW_TRUSTED_PROXIES=127.0.0.0/8,10.0.0.0/8
	trustedProxyEnv = "MEDREVIEW_TRUSTED_PROXIES"
)

// authConfig 认证配置。Enabled=false 时整个认证层不生效（默认行为不变）。
type authConfig struct {
	Enabled    bool
	Users      map[string]string // 用户名 → bcrypt 哈希
	Admins     map[string]bool   // 超管名单（可管理其他账号）
	Roles      map[string]string // 细粒度角色（operator / reviewer / viewer）；admins 成员恒为 admin
	SessionKey []byte
	AuditPath  string
	Secure     bool   // 只走 HTTPS 时置 true（Cookie 加 Secure）
	UsersPath  string // -auth-file 的路径；非空才支持在网页里改密码（要写回）
	Ephemeral  bool   // 临时凭据：正常退出时删除 users.json（下次启动重新配置）
	// TrustedProxies 显式配置的可信反代 CIDR（也支持单个 IP）。
	// 空 = 不信任任何代理头，X-Forwarded-For / X-Real-IP 一律忽略（安全默认）。
	// 只有直连 IP 命中这里，才会解析转发头；可用 trustedProxyEnv 环境变量设置。
	TrustedProxies []string
}

// authState 运行期状态：登录失败计数 + 审计文件句柄。
type authState struct {
	mu      sync.Mutex
	usersMu sync.Mutex // 保护 authCfg.Users 的读写（网页改密码会写）
	fails   map[string]*failRec
	failOps uint64 // 失败记录次数，用来摊薄全表清理
	trusted []*net.IPNet
	auditMu sync.Mutex
	audit   *os.File
}

type failRec struct {
	n     int
	first time.Time
}

// userHash 在 usersMu 下取一份密码哈希快照。
// bcrypt 比较慢，不能持锁比较；但读 Users map 必须持锁，
// 否则并发管理员写 map 会触发 Go 的 fatal error: concurrent map read and map write。
func (h *Handler) userHash(user string) (string, bool) {
	h.auth.usersMu.Lock()
	hash, ok := h.authCfg.Users[user]
	h.auth.usersMu.Unlock()
	return hash, ok
}

// usersChangeErr 区分「业务规则拒绝」与「落盘失败」，便于映射回原来的 HTTP 状态码。
type usersChangeErr struct {
	status int
	msg    string
}

func (e usersChangeErr) Error() string { return e.msg }

// commitUsers 在 usersMu 下串行完成：
//
//	拷贝内存快照 → mutate 校验/修改 → 原子写 users.json → 落盘成功后才替换内存。
//
// 旧实现先改内存、释放锁后再写盘，而且用固定 .tmp 名：并发管理员请求会互相踩
// 临时文件，落盘失败还会让内存与磁盘分叉。这里把整条链收进同一把锁里，
// 失败时直接返回、内存一字节不动，调用方按 writeUsersChangeErr 汇报即可。
func (h *Handler) commitUsers(mutate func(users map[string]string, admins map[string]bool, roles map[string]string) error) error {
	h.auth.usersMu.Lock()
	defer h.auth.usersMu.Unlock()

	users := make(map[string]string, len(h.authCfg.Users))
	for n, v := range h.authCfg.Users {
		users[n] = v
	}
	admins := make(map[string]bool, len(h.authCfg.Admins))
	for n, v := range h.authCfg.Admins {
		if v {
			admins[n] = true
		}
	}
	roles := make(map[string]string, len(h.authCfg.Roles))
	for n, v := range h.authCfg.Roles {
		roles[n] = v
	}
	if err := mutate(users, admins, roles); err != nil {
		return err
	}
	if err := persistUsers(h.authCfg.UsersPath, users, admins, roles, h.authCfg.Ephemeral); err != nil {
		return err
	}
	h.authCfg.Users = users
	h.authCfg.Admins = admins
	h.authCfg.Roles = roles
	return nil
}

// writeUsersChangeErr 把 commitUsers 的错误写成响应；业务拒绝用原状态码，
// 落盘失败统一 500 并记审计。返回 true 表示已写出响应。
func (h *Handler) writeUsersChangeErr(w http.ResponseWriter, r *http.Request, op, auditAction, failStatus string, err error) bool {
	var ce usersChangeErr
	if errors.As(err, &ce) {
		writeJSONStatus(w, ce.status, map[string]any{"error": ce.msg})
		return true
	}
	h.auth.logAudit(r, op, auditAction, failStatus)
	writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": "写入 users.json 失败"})
	return true
}

// parseTrustedProxies 把 CIDR / 单个 IP 列表解析成可匹配的网段。
// 非法条目直接忽略（宁可不信任，也不能因为写错一个 CIDR 就放行所有 XFF）。
func parseTrustedProxies(entries []string) []*net.IPNet {
	var out []*net.IPNet
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if _, n, err := net.ParseCIDR(e); err == nil {
			out = append(out, n)
			continue
		}
		if ip := net.ParseIP(e); ip != nil {
			if v4 := ip.To4(); v4 != nil {
				out = append(out, &net.IPNet{IP: v4, Mask: net.CIDRMask(32, 32)})
			} else {
				out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)})
			}
		}
	}
	return out
}

// ipTrusted 判断 ip 是否在可信代理网段内。
func ipTrusted(ip net.IP, trusted []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// newAuthState 初始化认证状态，并打开审计文件（失败不致命，只打日志）。
func newAuthState(cfg authConfig) *authState {
	st := &authState{fails: map[string]*failRec{}, trusted: parseTrustedProxies(cfg.TrustedProxies)}
	if cfg.AuditPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.AuditPath), 0o755); err == nil {
			if f, err := os.OpenFile(cfg.AuditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				st.audit = f
			} else {
				log.Printf("审计日志打不开（%s）：%v", cfg.AuditPath, err)
			}
		}
	}
	return st
}

// logAudit 追加一条 JSONL 审计记录（失败静默：审计不能影响主流程）。
func (st *authState) logAudit(r *http.Request, user, action, result string) {
	if st.audit == nil {
		return
	}
	rec := map[string]any{
		"ts":     time.Now().Format(time.RFC3339),
		"ip":     st.clientIP(r),
		"user":   user,
		"action": action,
		"result": result,
		"ua":     r.UserAgent(),
	}
	b, _ := json.Marshal(rec)
	st.auditMu.Lock()
	st.audit.Write(append(b, '\n'))
	st.auditMu.Unlock()
}

// clientIP 取客户端 IP，用于登录限流与审计。
//
// ⚠️ 2026-12 安全修正：旧逻辑只要 RemoteAddr 是 loopback/私网就采信 XFF 第一段。
// 公网反代场景下 RemoteAddr 恒为 loopback，攻击者每次带一个随机 XFF 就拿到一个新
// 限流键，loginMaxFail/loginWindow 形同虚设；而且以"是不是内网"当信任依据本身就不对
// —— 同一局域网里的任何人都能伪造这两个头。
//
// 新规则（显式可信代理）：
//  1. 只有直连 IP 落在 st.trusted（配置来源：authConfig.TrustedProxies 或环境变量
//     MEDREVIEW_TRUSTED_PROXIES，默认空）里，才解析 XFF / X-Real-IP；
//  2. 解析 XFF 时**从右向左**跳过所有可信代理跳，取第一个不可信地址 —— 右边的跳
//     是可信代理追加的，左边才可能是客户端（或上游不可信代理）留下的值；
//  3. 任何其他情况一律用 RemoteAddr，请求头一个都不看。
//
// 语义取舍：默认不信任任何代理，反代部署需显式配置可信网段才能恢复"按真实客户端
// IP 限流"；本机直连（无 XFF）的行为完全不变。
func (st *authState) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	direct := net.ParseIP(strings.TrimSpace(host))
	if st == nil || direct == nil || !ipTrusted(direct, st.trusted) {
		return host
	}
	// 直连方是显式配置的可信反代：XFF 从右往左找第一个不可信地址。
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(parts[i]))
			if ip == nil {
				continue // 畸形条目跳过，不影响后面的跳
			}
			if !ipTrusted(ip, st.trusted) {
				return ip.String()
			}
		}
	}
	// X-Real-IP 只有单个地址，同样不能是可信代理自己。
	if rip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); rip != nil {
		if !ipTrusted(rip, st.trusted) {
			return rip.String()
		}
	}
	return host
}

// ---------- 会话签名 ----------

// pwFingerprint 把 bcrypt 哈希折成一个短指纹，放进会话签名里。
//
// 为什么要它：会话 Cookie 一旦签出去就长期有效（默认 12 小时）。如果只签
// "用户名 + 过期时间"，那么**改密码并不能踢掉任何已登录的会话** —— 密码可能
// 正是因为怀疑泄露才改的，结果攻击者手里那份 Cookie 照样能用，改密码成了心理安慰。
// 把当前密码哈希的指纹签进去后，密码一变指纹就变，所有旧 Cookie 立刻失效。
// 哈希本身绝不进 Cookie（bcrypt 哈希可以被离线爆破），只放它的 sha256 前 8 字节。
func pwFingerprint(hash string) string {
	if hash == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(hash))
	return hex.EncodeToString(sum[:8])
}

// signSession 生成 "base64(payload).hex(hmac)"，payload = user|exp|pw指纹。
func signSession(key []byte, user string, exp time.Time, pwfp string) string {
	payload := fmt.Sprintf("%s|%d|%s", user, exp.Unix(), pwfp)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + hex.EncodeToString(mac.Sum(nil))
}

// verifySession 校验签名与有效期，返回用户名与密码指纹；失败返回空串。
func verifySession(key []byte, raw string) (user, pwfp string) {
	parts := strings.SplitN(raw, ".", 2)
	if len(parts) != 2 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	want := hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[1])) != 1 {
		return "", ""
	}
	f := strings.SplitN(string(payload), "|", 3)
	if len(f) != 3 {
		return "", ""
	}
	var exp int64
	if _, err := fmt.Sscanf(f[1], "%d", &exp); err != nil || time.Now().Unix() > exp {
		return "", ""
	}
	return f[0], f[2]
}

// ---------- 限流 ----------

// allowLogin 判断这个 IP 还能不能再试。窗口过期自动清零。
func (st *authState) allowLogin(ip string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	rec, ok := st.fails[ip]
	if !ok || time.Since(rec.first) > loginWindow {
		return true
	}
	return rec.n < loginMaxFail
}

// sweepExpiredLocked 清掉过期的失败记录。调用方必须持有 st.mu。
//
// 用"惰性清理"而不是后台 goroutine：失败记录只在登录路径产生，顺手清理即可，
// 不需要额外生命周期管理，也就不需要在 app.Close 里再加停止钩子（app.go 由别的组改）。
func (st *authState) sweepExpiredLocked(now time.Time) {
	for k, rec := range st.fails {
		if now.Sub(rec.first) > loginWindow {
			delete(st.fails, k)
		}
	}
}

// sweepExpired 清掉所有过期记录，返回清理条数（测试/运维可直接调用）。
func (st *authState) sweepExpired() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	before := len(st.fails)
	st.sweepExpiredLocked(time.Now())
	return before - len(st.fails)
}

// evictOldestLocked fails 达到容量上限时淘汰最早的一批，保证新 IP 仍能被限流跟踪。
// 一次淘汰 maxFailKeys/10（至少 need 条），避免满载后每个请求都做全表排序。
// 调用方必须持有 st.mu。
func (st *authState) evictOldestLocked(need int) {
	if need <= 0 || len(st.fails) < maxFailKeys {
		return
	}
	type item struct {
		key string
		at  time.Time
	}
	all := make([]item, 0, len(st.fails))
	for k, rec := range st.fails {
		all = append(all, item{k, rec.first})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	n := maxFailKeys / 10
	if n < need {
		n = need
	}
	if n > len(all) {
		n = len(all)
	}
	for _, it := range all[:n] {
		delete(st.fails, it.key)
	}
}

// noteLogin 记录一次登录结果。
func (st *authState) noteLogin(ip string, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if ok {
		delete(st.fails, ip)
		return
	}
	now := time.Now()
	st.failOps++
	// 定期 + 满载时清理，防止 fails map 随随机 IP 无限增长。
	if st.failOps%failSweepEvery == 0 || len(st.fails) >= maxFailKeys {
		st.sweepExpiredLocked(now)
	}
	rec, exists := st.fails[ip]
	if !exists || now.Sub(rec.first) > loginWindow {
		if len(st.fails) >= maxFailKeys {
			st.evictOldestLocked(1)
		}
		st.fails[ip] = &failRec{n: 1, first: now}
		return
	}
	rec.n++
}

// ---------- 请求侧 ----------

// sessionUser 从请求里取当前登录用户（未登录返回空串）。
//
// 除了验签，还要核对会话里带的密码指纹：密码改过 / 被超管重置过 / 账号被删，
// 指纹就对不上，旧 Cookie 立即作废。
func (h *Handler) sessionUser(r *http.Request) string {
	if h.auth == nil || !h.authCfg.Enabled {
		return ""
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	user, fp := verifySession(h.authCfg.SessionKey, c.Value)
	if user == "" {
		return ""
	}
	h.auth.usersMu.Lock()
	hash, ok := h.authCfg.Users[user]
	h.auth.usersMu.Unlock()
	if !ok || hash == "" {
		return "" // 用户已被删除
	}
	if subtle.ConstantTimeCompare([]byte(fp), []byte(pwFingerprint(hash))) != 1 {
		return "" // 密码已变更，旧会话作废
	}
	return user
}

// setSessionCookie 种下登录态。login / 改密码后都要用同一套参数，
// 免得某处漏了 HttpOnly 或 SameSite。
func (h *Handler) setSessionCookie(w http.ResponseWriter, user, hash string) {
	exp := time.Now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    signSession(h.authCfg.SessionKey, user, exp, pwFingerprint(hash)),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.authCfg.Secure,
		Expires:  exp,
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

// authEnabled 认证是否生效。
func (h *Handler) authEnabled() bool { return h.authCfg.Enabled }

// authExempt 免认证路径：登录页/登录接口/健康检查/静态图标样式。
// 只放行"登录前必须能看到"的东西，多一个都不给。
func authExempt(p string) bool {
	switch p {
	case "/login.html", "/api/login", "/api/health", "/favicon.ico",
		"/style.css", "/manifest.webmanifest",
		"/icon-192.png", "/icon-512.png", "/icon-maskable-512.png":
		return true
	}
	return false
}

// authWrap 认证中间件：未登录的 API 返回 401，页面重定向到登录页。
// 写操作额外校验 Origin（SameSite=Lax 之外的 CSRF 兜底）。
func (h *Handler) authWrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.authCfg.Enabled || authExempt(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		user := h.sessionUser(r)
		if user == "" {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"error":"未登录","login":"/login.html","api":1}`))
			} else {
				http.Redirect(w, r, "/login.html?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			}
			return
		}
		// CSRF：浏览器发起的写操作必须来自本站（Origin 缺失 = 非浏览器客户端，放行）
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if o := r.Header.Get("Origin"); o != "" {
				u, err := url.Parse(o)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					http.Error(w, "跨站请求被拒绝", http.StatusForbidden)
					h.auth.logAudit(r, user, r.Method+" "+r.URL.Path, "csrf-blocked")
					return
				}
			}
		}
		// 细粒度角色：按 routeMinRole 表判最低角色（2026-12-29）
		if min, need := routeMinRole[r.Method+" "+r.URL.Path]; need && roleRank[h.roleOf(user)] < roleRank[min] {
			h.auth.logAudit(r, user, "role-denied "+r.Method+" "+r.URL.Path, "denied")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"权限不足：需要 ` + min + ` 及以上角色","api":1}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleLogin POST /api/login {user,password}
func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !h.authCfg.Enabled {
		http.Error(w, "认证未启用", http.StatusNotFound)
		return
	}
	ip := h.auth.clientIP(r)
	if !h.auth.allowLogin(ip) {
		h.auth.logAudit(r, "", "login", "rate-limited")
		writeJSONStatus(w, http.StatusTooManyRequests, map[string]any{"error": "尝试过于频繁，请稍后再试"})
		return
	}
	var req struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	hash, ok := h.userHash(req.User)
	pass := []byte(req.Password)
	if !ok || bcrypt.CompareHashAndPassword([]byte(hash), pass) != nil {
		h.auth.noteLogin(ip, false)
		h.auth.logAudit(r, req.User, "login", "fail")
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"error": "用户名或密码错误"})
		return
	}
	h.auth.noteLogin(ip, true)
	h.setSessionCookie(w, req.User, hash)
	h.auth.logAudit(r, req.User, "login", "ok")
	h.mu.Lock()
	h.loginUser = req.User
	h.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "user": req.User})
}

// handleLogout POST /api/logout
func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	user := h.sessionUser(r)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	if user != "" {
		h.auth.logAudit(r, user, "logout", "ok")
	}
	writeJSON(w, map[string]any{"ok": true})
}

// securityHeaders 公网模式额外发的安全响应头（HSTS 只在 TLS 下加）。
func (h *Handler) securityHeaders(w http.ResponseWriter, r *http.Request) {
	if !h.authCfg.Enabled {
		return
	}
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
	if r.TLS != nil || h.authCfg.Secure {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
}

// loadAuthConfig 解析启动参数里的账号配置。
//
//	-auth user:pass          单账号（启动时 bcrypt 哈希）
//	-auth-file users.json    多账号：{"users":{"alice":"$2a$..."}}
//	-session-key <hex>       Cookie 签名密钥；不填则每次启动随机（重启需重新登录）
func loadAuthConfig(single, file, keyHex, audit, adminsFlag string, secure bool) (authConfig, error) {
	cfg := authConfig{Users: map[string]string{}, Admins: map[string]bool{}, Roles: map[string]string{}, AuditPath: audit, Secure: secure, UsersPath: file}
	// 显式可信代理：只能通过环境变量开启，默认空 = 一律不信转发头。
	// 放在这里而不是 main.go，避免和并行修改启动参数的组冲突。
	if env := os.Getenv(trustedProxyEnv); strings.TrimSpace(env) != "" {
		for _, s := range strings.Split(env, ",") {
			cfg.TrustedProxies = append(cfg.TrustedProxies, strings.TrimSpace(s))
		}
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return cfg, fmt.Errorf("读取 -auth-file 失败: %w", err)
		}
		var doc struct {
			Users     map[string]string `json:"users"`
			Admins    []string          `json:"admins"`
			Roles     map[string]string `json:"roles"`
			Ephemeral bool              `json:"ephemeral"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			return cfg, fmt.Errorf("解析 -auth-file 失败: %w", err)
		}
		for u, hash := range doc.Users {
			if !strings.HasPrefix(hash, "$2") {
				return cfg, fmt.Errorf("用户 %s 的密码不是 bcrypt 哈希（用 -hash-pass 生成）", u)
			}
			cfg.Users[u] = hash
		}
		for _, u := range doc.Admins {
			if _, ok := cfg.Users[u]; ok {
				cfg.Admins[u] = true
			}
		}
		// roles：只认 operator / reviewer / viewer；admin 只认 admins 名单。
		// 未知值、不存在的用户、admin 同名项一律忽略（向后兼容旧 users.json）
		for u, r := range doc.Roles {
			if _, ok := cfg.Users[u]; !ok {
				continue
			}
			if !validRole(r) || r == roleAdmin {
				continue
			}
			cfg.Roles[u] = r
		}
		for u := range cfg.Admins {
			delete(cfg.Roles, u)
		}
		cfg.Ephemeral = doc.Ephemeral
	}
	if single != "" {
		parts := strings.SplitN(single, ":", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return cfg, fmt.Errorf("-auth 格式应为 user:password")
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(parts[1]), 10)
		if err != nil {
			return cfg, err
		}
		cfg.Users[parts[0]] = string(hash)
	}
	// -admin name1,name2：把这些账号标成超管（建议配合 -auth-file 使用）
	for _, n := range strings.Split(adminsFlag, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if _, ok := cfg.Users[n]; !ok {
			return cfg, fmt.Errorf("-admin 指定的用户 %q 不存在", n)
		}
		cfg.Admins[n] = true
	}

	if len(cfg.Users) == 0 {
		return cfg, nil
	}
	cfg.Enabled = true
	if keyHex != "" {
		k, err := hex.DecodeString(keyHex)
		if err != nil || len(k) < 16 {
			return cfg, fmt.Errorf("-session-key 需为 >=32 位十六进制（16 字节）")
		}
		cfg.SessionKey = k
	} else {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			return cfg, err
		}
		cfg.SessionKey = k
		log.Println("提示：未指定 -session-key，本次启动的会话密钥是随机的，重启后需要重新登录。")
	}
	return cfg, nil
}

// ---------- 网页里的账号管理（2026-11-03）----------
// 只做"改自己的密码"：没有管理员概念，也没有增删用户的界面。
// 改完写回 -auth-file 指向的 users.json（原子替换），并记审计。

// authUserName 当前登录用户名（与 sessionUser 相同，语义化别名）。
func (h *Handler) authUserName(r *http.Request) string { return h.sessionUser(r) }

// handleAuthMe GET /api/auth/me → {user, users:[名字], canChange:bool}
func (h *Handler) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if !h.authCfg.Enabled {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "未启用认证"})
		return
	}
	me := h.authUserName(r)
	h.auth.usersMu.Lock()
	names := make([]string, 0, len(h.authCfg.Users))
	for n := range h.authCfg.Users {
		names = append(names, n)
	}
	h.auth.usersMu.Unlock()
	sort.Strings(names)
	writeJSON(w, map[string]any{
		"user":      me,
		"users":     names,
		"canChange": h.authCfg.UsersPath != "",
		"admin":     h.isAdmin(me),
		"role":      h.roleOf(me),
		"manage":    h.authCfg.UsersPath != "",
		"ephemeral": h.authCfg.Ephemeral,
	})
}

// handleChangePassword POST /api/auth/password {oldPassword,newPassword}
func (h *Handler) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if !h.authCfg.Enabled {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "未启用认证"})
		return
	}
	me := h.authUserName(r)
	if me == "" {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"error": "未登录"})
		return
	}
	if h.authCfg.UsersPath == "" {
		writeJSONStatus(w, http.StatusConflict, map[string]any{
			"error": "当前用 -auth 单账号启动，改密码需要改用 -auth-file users.json 后重启",
		})
		return
	}
	var req struct {
		Old string `json:"oldPassword"`
		New string `json:"newPassword"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		http.Error(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if len([]rune(req.New)) < 8 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "新密码至少 8 位"})
		return
	}

	hash, _ := h.userHash(me)
	if hash == "" || bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Old)) != nil {
		h.auth.logAudit(r, me, "password-change", "fail(old)")
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "当前密码不正确"})
		return
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.New), 10)
	if err != nil {
		http.Error(w, "生成失败", http.StatusInternalServerError)
		return
	}

	if err := h.commitUsers(func(users map[string]string, _ map[string]bool, _ map[string]string) error {
		if users[me] != hash {
			return usersChangeErr{http.StatusConflict, "账号已被其他操作修改，请重试"}
		}
		users[me] = string(newHash)
		return nil
	}); err != nil {
		h.auth.logAudit(r, me, "password-change", "fail(write)")
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": "写入 users.json 失败: " + err.Error()})
		return
	}
	// 当前这台设备换一张新 Cookie（其他设备上的旧 Cookie 随密码变更一起失效），
	// 否则用户改完密码会被自己踢回登录页 —— 那既突兀，也容易让人误以为改失败了。
	h.setSessionCookie(w, me, string(newHash))
	h.auth.logAudit(r, me, "password-change", "ok")
	writeJSON(w, map[string]any{"ok": true})
}

// persistUsers 原子写回 users.json：同目录唯一临时文件 → 写 + Sync + Close → 原子替换。
// 权限固定 0600：里面虽然是哈希，也属于凭据。
//
// 临时文件必须用 os.CreateTemp 取唯一名字：旧版固定 path+".tmp"，并发管理员请求
// 会同时打开同一个文件互相截断。句柄必须在 Rename 前 Close，否则 Windows 上
// 目标文件被占用时替换会失败（或被火绒/ Defender 短暂锁住时留下半截内容）。
func persistUsers(path string, users map[string]string, admins map[string]bool, roles map[string]string, ephemeral bool) error {
	var list []string
	for n := range admins {
		list = append(list, n)
	}
	sort.Strings(list)
	doc := map[string]any{"users": users, "admins": list}
	if len(roles) > 0 {
		rr := make(map[string]string, len(roles))
		for n, r := range roles {
			if validRole(r) && r != roleAdmin && r != roleReviewer {
				rr[n] = r
			}
		}
		if len(rr) > 0 {
			doc["roles"] = rr
		}
	}
	if ephemeral {
		doc["ephemeral"] = true
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		// Windows 上 chmod 基本无效，忽略
	}
	if err := atomicReplace(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// ---------- 超管（2026-11-03）----------
// 规则（刻意保守）：
//   · 超管只能由 -admin 启动参数或 users.json 的 admins 指定，**没有"第一个注册者自动成超管"**
//   · 超管可增删用户、重置任意用户密码、升降权
//   · 不能删除自己；不能把最后一个超管降级或删除（避免把自己锁死）
//   · 所有动作记审计

// 细粒度角色（2026-12-29）。等级 admin > operator > reviewer(默认) > viewer：
//   admin    超管：管理用户 + 全部权限
//   operator 操作员：换素材根 / 扫描 / 改阈值 / 清空整夹 / 整夹批量决策 / 导出到任意目录 / 分享
//   reviewer 审阅员（默认）：打标记 / 认领 / 下载打包 / 分享
//   viewer   只读：能看列表与预览，所有写操作与下载被拒
const (
	roleAdmin    = "admin"
	roleOperator = "operator"
	roleReviewer = "reviewer"
	roleViewer   = "viewer"
)

var roleRank = map[string]int{roleViewer: 0, roleReviewer: 1, roleOperator: 2, roleAdmin: 3}

func validRole(r string) bool { _, ok := roleRank[r]; return ok }

// roleOf 返回用户实际角色：admins 名单恒为 admin，否则看 Roles，缺省 reviewer。
// 一次加锁同时读 Admins 与 Roles，避免与持有 usersMu 的调用方形成嵌套锁。
func (h *Handler) roleOf(name string) string {
	if !h.authCfg.Enabled || name == "" {
		return roleReviewer
	}
	h.auth.usersMu.Lock()
	defer h.auth.usersMu.Unlock()
	if h.authCfg.Admins[name] {
		return roleAdmin
	}
	r := h.authCfg.Roles[name]
	if !validRole(r) || r == roleAdmin {
		return roleReviewer
	}
	return r
}

// requireMinRole 校验登录 + 最低角色。未启用认证时直接放行（保持开放局域网模式）。
func (h *Handler) requireMinRole(w http.ResponseWriter, r *http.Request, min string) (string, bool) {
	if !h.authCfg.Enabled {
		return "", true
	}
	me := h.sessionUser(r)
	if me == "" {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"error": "未登录"})
		return "", false
	}
	if roleRank[h.roleOf(me)] < roleRank[min] {
		h.auth.logAudit(r, me, "role-denied "+r.Method+" "+r.URL.Path, "denied")
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "权限不足：需要 " + min + " 及以上角色"})
		return "", false
	}
	return me, true
}

// isAdmin 当前用户是否超管（每次请求现查，撤销立即生效）。
func (h *Handler) isAdmin(name string) bool {
	if !h.authCfg.Enabled || name == "" {
		return false
	}
	h.auth.usersMu.Lock()
	defer h.auth.usersMu.Unlock()
	return h.authCfg.Admins[name]
}

// snapshotAdmins 拷贝一份超管名单（持久化用）。
func (h *Handler) snapshotAdmins() map[string]bool {
	h.auth.usersMu.Lock()
	defer h.auth.usersMu.Unlock()
	out := make(map[string]bool, len(h.authCfg.Admins))
	for n, v := range h.authCfg.Admins {
		if v {
			out[n] = true
		}
	}
	return out
}

// requireAdmin 校验登录 + 超管身份；返回操作者名字。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) (string, bool) {
	me := h.sessionUser(r)
	if me == "" {
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"error": "未登录"})
		return "", false
	}
	if !h.isAdmin(me) {
		h.auth.logAudit(r, me, "admin", "denied")
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "需要超管权限"})
		return "", false
	}
	return me, true
}

// validUserName 用户名白名单：1..32 个字符，不含控制字符与冒号（避免和 user:pass 混淆）。
// 竖线 '|' 必须禁：会话 payload 是 user|exp|pw指纹，verifySession 用 SplitN("|",3)
// 切三段。用户名里带 '|' 会多出一段，解析出来的指纹错位（或伪造出另一段），
// 属于解析分隔符注入。新增会话分隔符时也要同步加到这里的禁用集合。
func validUserName(n string) bool {
	n = strings.TrimSpace(n)
	if n == "" || len([]rune(n)) > 32 {
		return false
	}
	for _, c := range n {
		if c < 0x20 || c == ':' || c == '/' || c == '\\' || c == '|' {
			return false
		}
	}
	return true
}

// GET /api/admin/users → [{name, admin, role, self}]
func (h *Handler) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	me, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	h.auth.usersMu.Lock()
	names := make([]string, 0, len(h.authCfg.Users))
	for n := range h.authCfg.Users {
		names = append(names, n)
	}
	admins := make(map[string]bool, len(h.authCfg.Admins))
	for n, v := range h.authCfg.Admins {
		admins[n] = v
	}
	roles := make(map[string]string, len(h.authCfg.Roles))
	for n, v := range h.authCfg.Roles {
		roles[n] = v
	}
	h.auth.usersMu.Unlock()
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		role := roleReviewer
		if admins[n] {
			role = roleAdmin
		} else if v := roles[n]; validRole(v) && v != roleAdmin {
			role = v
		}
		out = append(out, map[string]any{"name": n, "admin": admins[n], "role": role, "self": n == me})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	writeJSON(w, map[string]any{"users": out, "me": me})
}

// POST /api/admin/users {name,password,admin}
func (h *Handler) handleAdminCreateUser(w http.ResponseWriter, r *http.Request) {
	op, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if h.authCfg.UsersPath == "" {
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "需要 -auth-file 模式才能管理用户"})
		return
	}
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Admin    bool   `json:"admin"`
		Role     string `json:"role"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		http.Error(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if req.Role != "" && !validRole(req.Role) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "角色只能是 admin / operator / reviewer / viewer"})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !validUserName(req.Name) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "用户名需 1-32 个字符，不能含冒号、斜杠或竖线"})
		return
	}
	if len([]rune(req.Password)) < 8 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "密码至少 8 位"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), 10)
	if err != nil {
		http.Error(w, "生成失败", http.StatusInternalServerError)
		return
	}
	if err := h.commitUsers(func(users map[string]string, admins map[string]bool, roles map[string]string) error {
		if _, exists := users[req.Name]; exists {
			return usersChangeErr{http.StatusConflict, "用户已存在"}
		}
		users[req.Name] = string(hash)
		if req.Admin || req.Role == roleAdmin {
			admins[req.Name] = true
			delete(roles, req.Name)
		} else if req.Role != "" && req.Role != roleReviewer {
			roles[req.Name] = req.Role
		}
		return nil
	}); err != nil {
		h.writeUsersChangeErr(w, r, op, "admin-create "+req.Name, "fail(write)", err)
		return
	}
	h.auth.logAudit(r, op, "admin-create "+req.Name, "ok")
	writeJSON(w, map[string]any{"ok": true})
}

// POST /api/admin/users/password {name,password} —— 超管重置任意用户密码
func (h *Handler) handleAdminResetPassword(w http.ResponseWriter, r *http.Request) {
	op, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if h.authCfg.UsersPath == "" {
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "需要 -auth-file 模式才能管理用户"})
		return
	}
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		http.Error(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if len([]rune(req.Password)) < 8 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "密码至少 8 位"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), 10)
	if err != nil {
		http.Error(w, "生成失败", http.StatusInternalServerError)
		return
	}
	if err := h.commitUsers(func(users map[string]string, _ map[string]bool, _ map[string]string) error {
		if _, exists := users[req.Name]; !exists {
			return usersChangeErr{http.StatusNotFound, "用户不存在"}
		}
		users[req.Name] = string(hash)
		return nil
	}); err != nil {
		h.writeUsersChangeErr(w, r, op, "admin-reset "+req.Name, "fail(write)", err)
		return
	}
	h.auth.logAudit(r, op, "admin-reset "+req.Name, "ok")
	writeJSON(w, map[string]any{"ok": true})
}

// POST /api/admin/users/delete {name}
func (h *Handler) handleAdminDeleteUser(w http.ResponseWriter, r *http.Request) {
	op, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if h.authCfg.UsersPath == "" {
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "需要 -auth-file 模式才能管理用户"})
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if req.Name == op {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "不能删除自己"})
		return
	}
	if err := h.commitUsers(func(users map[string]string, admins map[string]bool, roles map[string]string) error {
		if _, exists := users[req.Name]; !exists {
			return usersChangeErr{http.StatusNotFound, "用户不存在"}
		}
		// 最后一名超管不能删
		if admins[req.Name] {
			n := 0
			for _, v := range admins {
				if v {
					n++
				}
			}
			if n <= 1 {
				return usersChangeErr{http.StatusBadRequest, "这是最后一个超管，不能删除"}
			}
		}
		delete(users, req.Name)
		delete(admins, req.Name)
		delete(roles, req.Name)
		return nil
	}); err != nil {
		h.writeUsersChangeErr(w, r, op, "admin-delete "+req.Name, "fail(write)", err)
		return
	}
	h.auth.logAudit(r, op, "admin-delete "+req.Name, "ok")
	writeJSON(w, map[string]any{"ok": true})
}

// POST /api/admin/users/role {name,admin}
func (h *Handler) handleAdminSetRole(w http.ResponseWriter, r *http.Request) {
	op, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if h.authCfg.UsersPath == "" {
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "需要 -auth-file 模式才能管理用户"})
		return
	}
	var req struct {
		Name  string `json:"name"`
		Admin bool   `json:"admin"`
		Role  string `json:"role"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "请求格式错误", http.StatusBadRequest)
		return
	}
	if req.Role != "" && !validRole(req.Role) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "角色只能是 admin / operator / reviewer / viewer"})
		return
	}
	if err := h.commitUsers(func(users map[string]string, admins map[string]bool, roles map[string]string) error {
		if _, exists := users[req.Name]; !exists {
			return usersChangeErr{http.StatusNotFound, "用户不存在"}
		}
		// 旧接口形态 {name, admin} 保持兼容：只动 admins，不碰 roles
		if req.Role == "" {
			if !req.Admin && admins[req.Name] {
				if countAdmins(admins) <= 1 {
					return usersChangeErr{http.StatusBadRequest, "这是最后一个超管，不能降级"}
				}
			}
			if req.Admin {
				admins[req.Name] = true
				delete(roles, req.Name)
			} else {
				delete(admins, req.Name)
			}
			return nil
		}
		// 新接口 {name, role}
		if req.Role != roleAdmin && admins[req.Name] && countAdmins(admins) <= 1 {
			return usersChangeErr{http.StatusBadRequest, "这是最后一个超管，不能降级"}
		}
		if req.Role == roleAdmin {
			admins[req.Name] = true
			delete(roles, req.Name)
		} else {
			delete(admins, req.Name)
			if req.Role == roleReviewer {
				delete(roles, req.Name) // reviewer 是默认角色，不用显式存
			} else {
				roles[req.Name] = req.Role
			}
		}
		return nil
	}); err != nil {
		h.writeUsersChangeErr(w, r, op, "admin-role "+req.Name, "fail(write)", err)
		return
	}
	action := "admin-demote "
	if req.Role != "" {
		action = "role-set " + req.Role + " "
	} else if req.Admin {
		action = "admin-promote "
	}
	h.auth.logAudit(r, op, action+req.Name, "ok")
	writeJSON(w, map[string]any{"ok": true})
}

func countAdmins(admins map[string]bool) int {
	n := 0
	for _, v := range admins {
		if v {
			n++
		}
	}
	return n
}

// cleanupEphemeralAuth 正常退出时删除临时超管凭据（users.json 本身标了 ephemeral 才删）。
func cleanupEphemeralAuth(h *Handler) {
	if h == nil || !h.authCfg.Enabled || !h.authCfg.Ephemeral || h.authCfg.UsersPath == "" {
		return
	}
	if err := os.Remove(h.authCfg.UsersPath); err == nil {
		log.Printf("临时超管凭据已清除：%s", h.authCfg.UsersPath)
	}
}
