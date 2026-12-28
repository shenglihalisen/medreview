package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"medreview/qc"
)

// ---------------------------------------------------------------- 运行参数

// appConfig 一次运行要用的全部参数（命令行标志解析后的结果）。
//
// gui / console 两种构建共用同一套启动流程，差别只在最后一步：
// console 版阻塞在 srv.Serve 上，gui 版把 HTTP 服务丢到后台、主线程交给本地窗口。
type appConfig struct {
	root       string // 素材根目录（命令行 -root，或拖到图标上的那个文件夹）
	addr       string // 监听地址，例如 :8080
	dbPath     string // 审阅状态数据库
	dbExplicit bool   // 是否由用户显式指定了 -db（指定后跨重启保留，启动/退出都不自动清库）
	cacheDir   string // 转码缓存目录
	token      string // 下载口令，空 = 随机生成
	tokenGiven bool   // 是否由用户显式指定（-token）。false = 随机生成的，
	// 打印时要说明清楚，否则用户看到日志里那串 hex 会以为程序"编造"了口令。
	openDL          bool // 关闭下载口令校验
	allowQueryToken bool // 允许 ?t=口令 鉴权（默认关，见 main.go 的 -allow-query-token）

	// --- 前后端分离（2026-11-03）---
	apiOnly          bool     // 只出 API，不挂静态前端
	webRoot          string   // 外置前端目录（覆盖内嵌 web/）
	corsOrigins      []string // 额外允许的前端来源（-cors 逗号分隔）
	corsLAN          bool     // 放行私有网段来源（-cors-lan，默认 true）
	adminToken       string   // 管理口令（远端 browse/scan）
	allowRemoteAdmin bool     // 允许非本机管理操作（需 adminToken）

	// --- 公网模式（2026-11-03）---
	authSingle string // -auth user:pass
	authFile   string // -auth-file users.json
	sessionKey string // -session-key 十六进制
	auditPath  string // -audit-log 路径
	tlsCert    string // -tls-cert
	tlsKey     string // -tls-key
	publicMode bool   // -public：强制认证 + 安全默认值
	admins     string // -admin 逗号分隔的超管名单
	adminUser  string // -admin-user：启动时问密码的唯一超管
	adminHash  string // 上面那个账号的 bcrypt 哈希（内存态，不落盘）
	vjobs      int    // 视频预热并发数
	qcAI       bool   // -qc-ai：启用 AI 质量检测（第 8 个检测器）
	qcHW       string // QC 视频解码："cpu"=软解；"cuda"/"qsv"/"d3d11va"=只用那一条；"auto"=探测择优。对应 -qcdec
	encHW      string // 视频转码编码："cpu"=libx264；"nvenc"/"qsv"/"amf"=只用那一个；"auto"=择优。对应 -enc
	autoClose  bool   // QC 全部完成后自动退出（硬件测试脚本用）
	vres       int    // 视频转码规格（较小边封顶）
	ires       int    // 图片预览规格（较小边封顶）
	vkeep      bool   // 保留上一轮的转码产物
	autoOpen   bool   // 启动后自动打开下载页
	logFile    string // 日志文件路径
	csvPath    string // 退出时把审阅标记导出的 CSV 路径（空 = 与数据库同目录 <库名>-review.csv）
}

// app 一次运行起来的全部零件。
//
// 之所以把这些东西从 main() 里拆出来：本地窗口（wails 版控制台）要能**就地改配置** ——
// 换素材根目录、改下载口令、改监听地址都不用重启程序：
//
//	换根目录 → SetRoot：store 内部换个指针，再扫一遍（ scanner 会顺手持久化）
//	改口令   → SetToken：Handler 里的口令换成新的，带口令的下载页地址跟着重算
//	改地址   → Rebind：  关掉旧的 listener/server，按新地址重新占端口再 Serve
//
// console 版完全用不到后面三个，但走的是同一份启动代码，行为不会长歪。
type app struct {
	cfg appConfig

	db      *sql.DB
	store   *Store
	scanner *Scanner
	videos  *VideoService
	images  *ImageService
	qc      *QCManager
	hub     *Hub
	h       *Handler

	logs    *logRing // 日志环形缓冲：本地窗口从这里拉实时日志
	logPath string   // 日志文件落盘路径

	// netMu 护住 listener 和 server 这一对：改地址要「先关旧的、再起新的」，
	// 不能和网络线程同时动。
	netMu sync.Mutex
	ln    net.Listener
	srv   *http.Server

	// urlMu 护住下面这堆对外地址：它们在绑定端口后算出，
	// 改口令/改地址时会重算，本地窗口读的时候不能读到半新半旧的一组。
	urlMu       sync.RWMutex
	token       string
	reviewURL   string
	downloadURL string
	lanURLs     []string
	lanDLURL    string

	// 预热状态：换素材目录会取消上一轮，免得两轮抢 CPU
	warmMu      sync.Mutex
	warmCancel  context.CancelFunc
	warmSeq     int
	warmWG      sync.WaitGroup // 预热 goroutine + onFinish 流水线的存活计数，Close 等待它们退出
	warmStageMu sync.Mutex     // 串行化 onFinish 触发的整条预热流水线（重扫不能两条并跑）
	closing     atomic.Bool    // Close 已开始：禁止再启动新的预热/流水线
	// warmConc 这次预热要用几个转码并发。0 = 用配置里的 vjobs；
	// 视频转码与 QC 并行时由启动流程压到 2，免得 ffmpeg 进程总数失控。
	warmConc int

	closeOnce   sync.Once // Close 整体只做一次（defer / Ctrl+C / 停止按钮 多入口）
	cleanupOnce sync.Once // 退出清缓存只做一次（defer Close / Ctrl+C / 停止按钮 多个入口）

	openedBrowser atomic.Bool // 启动阶段已经弹过浏览器就不要再弹第二次（跨 goroutine 读写）
}

// newApp 打开数据库并建好全部服务。这里**不占端口** —— 占端口是 bind() 的事。
func newApp(cfg appConfig, logs *logRing, logPath string) (*app, error) {
	a := &app{cfg: cfg, logs: logs, logPath: logPath}

	db, err := openDB(cfg.dbPath)
	if err != nil {
		return nil, err
	}
	a.db = db

	a.hub = NewHub()
	a.scanner = NewScanner(db, a.hub)
	a.store = NewStore(db, cfg.root)
	a.videos, err = NewVideoService(a.store, cfg.cacheDir, cfg.vres, a.hub)
	if err != nil {
		return nil, err
	}
	a.images, err = NewImageService(a.store, cfg.cacheDir, cfg.ires, a.hub)
	if err != nil {
		return nil, err
	}
	// 把 a.images 传给 QC：QC 对相机 RAW 可以直接复用预览缓存，
	// 省掉第二次 ImageMagick 解码（解码 RAW 是整条链路最贵的一步）。
	a.qc = NewQCManager(findTool("ffmpeg"), findTool("ffprobe"), findTool("magick"), cfg.cacheDir, a.store, a.hub, a.images, cfg.qcAI)

	tok := cfg.token
	if tok == "" {
		tok = randomToken()
	}
	a.token = tok
	// 记下口令是不是用户自己指定的：随机生成的要能在打印时说明白，
	// 否则用户看到日志里那串 24 位 hex 会以为程序编造了口令（2026-10-10 反馈）。
	a.cfg.tokenGiven = cfg.token != ""

	a.h = &Handler{
		store:   a.store,
		scanner: a.scanner,
		// BUG-2：本机窗口和 /api/scan 共用同一个换根入口，顺序与串行化只有一份。
		setRoot:          a.SetRoot,
		video:            a.videos,
		images:           a.images,
		qc:               a.qc,
		hub:              a.hub,
		dlToken:          tok,
		noToken:          cfg.openDL,
		allowQueryToken:  cfg.allowQueryToken,
		apiOnly:          cfg.apiOnly,
		webRoot:          cfg.webRoot,
		corsOrigins:      cfg.corsOrigins,
		corsLAN:          cfg.corsLAN,
		adminToken:       cfg.adminToken,
		allowRemoteAdmin: cfg.allowRemoteAdmin,
		markerDBPath:     cfg.dbPath,
		logs:             logs,
		logPath:          logPath,
		// 「有没有本地窗口」：gui / wails 版都有，console 版只有黑窗口
		gui: buildMode != "console",
	}
	// 自动发现：数据库同目录有 users.json 就启用登录（配合 -setup 使用，
	// 日常启动不需要任何认证参数）
	if a.cfg.authFile == "" {
		if p := defaultUsersPath(a.cfg.dbPath); fileExists(p) {
			a.cfg.authFile = p
			log.Printf("发现 %s，自动启用登录", p)
		}
	}

	authCfg, err := loadAuthConfig(a.cfg.authSingle, a.cfg.authFile, a.cfg.sessionKey, a.cfg.auditPath, a.cfg.admins, a.cfg.tlsCert != "" || a.cfg.publicMode)
	if err != nil {
		return nil, err
	}
	// -admin-user：用启动时输入的密码覆盖该账号，并**只保留这一个超管**
	// （用户明确要求"只要一个"；文件里的其他超管会被清掉，日志里说明）
	if a.cfg.adminUser != "" {
		if authCfg.Users == nil {
			authCfg.Users = map[string]string{}
		}
		if authCfg.Admins == nil {
			authCfg.Admins = map[string]bool{}
		}
		if authCfg.Roles == nil {
			authCfg.Roles = map[string]string{}
		}
		if len(authCfg.Admins) > 0 {
			log.Printf("-admin-user 生效：本次只保留超管 %q，忽略 users.json 里的其他超管", a.cfg.adminUser)
		}
		authCfg.Users[a.cfg.adminUser] = a.cfg.adminHash
		authCfg.Admins = map[string]bool{a.cfg.adminUser: true}
		authCfg.Enabled = true
	}

	a.h.authCfg = authCfg
	a.h.auth = newAuthState(authCfg)
	a.cfg.publicMode = a.cfg.publicMode || authCfg.Enabled
	if authCfg.Enabled {
		log.Printf("认证已启用：%d 个账号，会话 %s，审计=%q", len(authCfg.Users), sessionTTL, a.cfg.auditPath)
		if authCfg.Ephemeral {
			log.Printf("超管凭据为临时用途：正常退出后自动删除 %s（下次启动需重新配置）", authCfg.UsersPath)
		}
	}

	a.h.startShareGC()
	// 仪表盘增量推送：先建再接回调，最后启动循环。
	// 顺序有讲究 —— 回调必须在 Start 之前接好，否则启动那一瞬的转码/QC
	// 进展会找不到人标脏，页面要等下一次别的事件才更新。
	a.h.dash = NewDashboard(a.h)
	a.scanner.onChange = func() { a.h.dash.Mark(SecScan) }
	a.videos.onChange = func() {
		a.h.dash.Mark(SecVTrans, SecMedia, SecIssues)
	}
	a.qc.onChange = func() { a.h.dash.Mark(SecQC, SecIssues) }
	// SSE 建连即刻下发全量快照：页面连上就是完整的，不用先 GET 一次 dashboard。
	a.hub.SetOnConnect(func() any {
		return map[string]any{"type": "snapshot", "sections": a.h.dash.Full()}
	})
	a.h.dash.Start()
	// reviewURL / downloadURL / lanURLs 要等端口真正占住、拿到真实端口后才填

	// 显卡选择拆成两路（2026-10-04）：转码编码与 QC 解码各问各的，互不牵连。
	// 视频**转码编码**：cpu=libx264 / nvenc|qsv|amf=只用那一个 / auto=都比速度（快 20%+ 才换）
	a.videos.SetEncChoice(a.cfg.encHW)
	// 视频 **QC 解码**：cpu=软解 / cuda|qsv|d3d11va=只用那一条 / auto=探测择优（结论存库复用）
	a.qc.SetHWChoice(a.cfg.qcHW)
	// 探测结论存库：硬件不变的话下次启动直接复用，省掉 4 段 30 秒素材的试跑（~7 秒）
	a.qc.SetMetaStore(a.store)
	// 判定阈值：启动时恢复上次调整值（故意不重跑——盘上的结果就是按它算的），
	// 并把生效 qc_version 接到阈值指纹上：运行中改阈值 → 旧结果失配自动重跑；
	// 改回默认 → 指纹归零，未被覆盖的默认结果直接复用。见 qc/thresholds.go。
	a.qc.LoadThresholdsStored()
	a.store.SetQCVersionFn(func() int {
		// AI 开关会改变 flags 语义（多出 bit8），必须进版本号，否则开关前后结果互串
		return qc.VersionForAI(a.qc.CurrentThresholds(), a.qc.AIAvailable(), a.qc.AIModelHash())
	})
	// 扫描完成后 invalidate 掉目录计数缓存，并按用户定的顺序串行跑四步：
	// ① 图片转码预热 → ② 图片 QC → ③ 视频转码 → ④ 视频 QC（2026-10-01）。
	// 全在一个后台 goroutine 里顺序执行 —— 视频转码/QC 都是重活，和图片的混跑
	// 会抢 ffmpeg，启动阶段反而更慢。
	a.scanner.onFinish = func() {
		a.store.invalidate()
		// 串行化整条流水线：重扫/换根目录时不会同时跑两条抢 warmConc 与 ffmpeg
		a.warmMu.Lock()
		if a.closing.Load() {
			a.warmMu.Unlock()
			return
		}
		a.warmWG.Add(1)
		a.warmMu.Unlock()
		go func() {
			defer a.warmWG.Done()
			a.warmStageMu.Lock()
			defer a.warmStageMu.Unlock()
			if a.closing.Load() {
				return
			}
			// ① 图片转码预热：全库图片逐目录预热（浏览器还没进来就先把缩略图备好）
			if ids, err := a.store.FolderDescendants(1); err == nil {
				a.images.WarmFolders(append([]int64{1}, ids...)...)
			} else {
				log.Printf("图片预热跳过（列目录失败）: %v", err)
			}
			log.Println("顺序执行 ①/④ 图片转码预热完成")
			// ② 图片 QC
			a.qc.WarmKind(kindImage)
			log.Println("顺序执行 ②/④ 图片 QC 完成")
			// ③④ 视频转码 ∥ 视频 QC（2026-10-02 起并行，原来是串行的）：
			// 两者不再抢同一个瓶颈 —— 转码编码有显卡编码器（NVENC/QSV/AMF），
			// QC 解码是 CPU 软解（实测显卡解码反而慢一倍）。于是同时开跑，
			// 墙钟从「两串之和」变成「取较长者」。
			// 转码并发压到 2 路：它的活轻了（GPU 编码 ~0.7s vs 软编 2.6s），
			// 重活是 QC 那边 3 路并发的全片抽帧， ffmpeg 进程总数控制在 5 个以内。
			a.setWarmConc(2)
			var wgPar sync.WaitGroup
			wgPar.Add(1)
			go func() {
				defer wgPar.Done()
				// ③ 视频转码（WarmUp 内部会打"启动成功"横幅）
				a.startWarmup()
			}()
			// ④ 视频 QC
			a.qc.WarmKind(kindVideo)
			log.Println("并行执行 ④/④ 视频 QC 完成")
			wgPar.Wait()
			log.Println("并行执行 ③/④ 视频转码完成")
			a.setWarmConc(0)
			// autoclose：硬件测试脚本用 —— QC 全部完成后优雅退出（先落库再退）
			if a.cfg.autoClose && !a.closing.Load() {
				log.Println("autoclose: 全部完成，自动退出")
				go func() {
					time.Sleep(300 * time.Millisecond)
					a.Close()
					os.Exit(0)
				}()
			}
		}()
	}
	return a, nil
}

// setWarmConc 在 warmMu 下写预热并发数（onFinish 回调与 startWarmup 分属不同 goroutine）。
func (a *app) setWarmConc(n int) {
	a.warmMu.Lock()
	a.warmConc = n
	a.warmMu.Unlock()
}

// Close 进程退出前的收尾：取消预热、清空临时缓存、释放数据库、清掉整库。
//
// 正常返回路径（窗口关闭 / main return）都会走到；被硬杀（关黑窗口/taskkill）
// 没机会执行 —— 那种情况由 main() 里的**启动兜底 wipeDB** 接住，
// 所以无论怎么退，桌面都不会留下上一轮的库。
//
// 顺序很讲究：
//  1. 先停 HTTP 服务（Shutdown/Close），别让退出瞬间仍有请求进来写库；
//  2. 取消并等待预热 / QC / ffmpeg 退出，之后才清缓存 —— 否则 ffmpeg 还在写缓存；
//  3. 停仪表盘与分享 GC（它们要查库），再落 CSV、关库；
//  4. 最后清库 / 清凭据 / 清清单（清单保留最后一次写出的那一份）。
//
// 清库必须排在 a.db.Close() 之后：句柄没放就删文件，Windows 上删不掉（文件被占用）。
func (a *app) Close() {
	a.closeOnce.Do(func() {
		// 1) 标记退出并取消预热；closing 与 warmWG.Add 共用 warmMu，之后不会再有新 Add。
		a.warmMu.Lock()
		a.closing.Store(true)
		if a.warmCancel != nil {
			a.warmCancel()
			a.warmCancel = nil
		}
		a.warmMu.Unlock()

		// 2) 先停 HTTP 服务：listener 与 server 一起放掉，不再接新请求。
		a.netMu.Lock()
		srv, ln := a.srv, a.ln
		a.srv, a.ln = nil, nil
		a.netMu.Unlock()
		if srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = srv.Shutdown(ctx)
			cancel()
			_ = srv.Close()
		}
		if ln != nil {
			_ = ln.Close()
		}

		// 仪表盘推送循环必须**先停**再关库：它的区块计算要查库，不先停就会在
		// db.Close() 之后继续算，把 "sql: database is closed" 刷进日志。
		if a.h != nil {
			a.h.dash.Stop()
			a.h.stopShareGC()
		}

		// 3) 等预热 / QC / ffmpeg 退出后再清临时缓存，避免与 ffmpeg 抢写缓存目录。
		waitWGTimeout(&a.warmWG, 5*time.Second)
		// BUG-5：AI 进程池（3 个常驻 qcai worker，各约 120MB）必须显式关闭，
		// 不能靠 stdin EOF 自然退出。svc 在同包的 qcmanager.go 里持有（不改那个文件），
		// QCService.Close 的实现写在 qc/ai.go，这里只管调用。
		if a.qc != nil {
			a.qc.Cancel()
			a.waitQCIdle(5 * time.Second)
			if a.qc.svc != nil {
				a.qc.svc.Close()
			}
		}
		a.cleanupTemp()
		if a.db != nil {
			// 先落 CSV 再关库：库一关就查不动 review 了，而这份 CSV 是标记唯一的去处。
			exportReviewCSV(reviewCSVMakePath(a.cfg.dbPath, a.cfg.csvPath), a.db)
			_ = a.db.Close()
		}
		// 「已完成全部」引子：勾过就清理密码与审阅数据；没勾不动。
		if sessionDone(a.cfg.dbPath) {
			authPath := ""
			if a.h != nil {
				authPath = a.h.authCfg.UsersPath
			}
			cleanupCompletedSession(a.cfg, authPath)
		} else {
			// 旧机制兜底：临时超管（users.json 标了 ephemeral）退出即删
			cleanupEphemeralAuth(a.h)
		}

		// 退出清库：默认的临时库（没显式写 -db）连 medreview.db / -wal / -shm 一起删；
		// 显式指定了 -db 的不删，跨重启保留（审阅记录和历史批注名都在里面）。
		if !a.cfg.dbExplicit {
			wipeDB(a.cfg.dbPath)
		}
		// 退出清理程序自己生成的临时清单：保留最后一次 writeManifest 写出的那一份，
		// 其余旧清单删掉。只动程序工作目录里符合我们命名模式的文件。
		cleanupManifestsOnExit(currentManifestPath())
	})
}

// waitWGTimeout 有界等待 WaitGroup：退出时不能无限卡在子进程上。
func waitWGTimeout(wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Println("等待后台预热退出超时，继续清理")
	}
}

// waitQCIdle 等 QCManager 的信号量排空，确认在飞的 QC / ffmpeg 已退出。
// QCManager.sem 容量 3，每个 QC worker 占一个令牌并在 defer 里归还。
func (a *app) waitQCIdle(timeout time.Duration) {
	if a.qc == nil || a.qc.sem == nil {
		return
	}
	total := cap(a.qc.sem)
	deadline := time.Now().Add(timeout)
	acquired := 0
loop:
	for acquired < total {
		remain := time.Until(deadline)
		if remain <= 0 {
			log.Println("等待 QC 退出超时，继续清理")
			break
		}
		timer := time.NewTimer(remain)
		select {
		case a.qc.sem <- struct{}{}:
			acquired++
			timer.Stop()
		case <-timer.C:
			log.Println("等待 QC 退出超时，继续清理")
			timer.Stop()
			break loop
		}
	}
	for i := 0; i < acquired; i++ {
		<-a.qc.sem
	}
}

// ---------------------------------------------------------------- 绑定端口与地址

// bind 占住端口、算出对外地址、把它们交给网页Handler并写 urls.txt。
//
// 顺序很讲究：**必须先占住端口，再报地址和口令**。反过来的话，端口被占用时
// 会先打印一个"看起来能用"的口令，用户拿着它去访问，命中的却是已经在跑的那个实例，
// 现象是"当前页面无下载权限"—— 很难排查。
func (a *app) bind() error {
	a.netMu.Lock()
	defer a.netMu.Unlock()

	ln, err := net.Listen("tcp", a.cfg.addr)
	if err != nil {
		log.Printf("无法监听 %s: %v", a.cfg.addr, err)
		if isAddrInUse(err) {
			log.Println("端口已被占用：很可能已经有一个审阅服务在跑（例如上一个窗口还没关）。")
			log.Println("请关掉那个窗口后重新启动；如果确实要同时跑两个，换端口：-addr :8081")
		}
		return err
	}
	// TLS：给了证书就把 listener 包成 tls，三条服务路径（Serve/serveNow/rebind）不用改
	if a.cfg.tlsCert != "" && a.cfg.tlsKey != "" {
		cert, err := tls.LoadX509KeyPair(a.cfg.tlsCert, a.cfg.tlsKey)
		if err != nil {
			ln.Close()
			return fmt.Errorf("加载 TLS 证书失败: %w", err)
		}
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	}

	a.ln = ln
	a.computeURLsLocked()
	a.publishURLsLocked()
	return nil
}

// computeURLsLocked 从**真实监听地址**算出对外URL。必须在 netMu 下调用。
//
// 用真实端口而不是解析 -addr 字符串：-addr :0（让系统挑端口）时字符串里的端口是 0，
// 直接拿去拼会给出一个打不开的地址；-addr 0.0.0.0:8080 也统一换成 127.0.0.1，
// "0.0.0.0" 在浏览器里不是个能访问的地址。
func (a *app) computeURLsLocked() {
	port := 0
	if a.ln != nil {
		if ta, ok := a.ln.Addr().(*net.TCPAddr); ok {
			port = ta.Port
		}
	}

	host := a.cfg.addr
	if host[0] == ':' {
		host = "127.0.0.1" + host
	}
	reviewURL := "http://" + host + "/review.html"
	downloadURL := "http://" + host + "/download.html"
	if !a.cfg.openDL && a.cfg.allowQueryToken {
		downloadURL += "?t=" + a.token
	}

	if port > 0 {
		if sh, _, serr := net.SplitHostPort(a.cfg.addr); serr == nil {
			if sh == "" || sh == "0.0.0.0" || sh == "::" || sh == "[::]" {
				sh = "127.0.0.1"
			}
			reviewURL = fmt.Sprintf("http://%s:%d/review.html", sh, port)
			downloadURL = fmt.Sprintf("http://%s:%d/download.html", sh, port)
			if !a.cfg.openDL && a.cfg.allowQueryToken {
				downloadURL += "?t=" + a.token
			}
		}
	}

	// 只有"绑了全网卡"才去枚举局域网地址：显式绑了某个具体 IP，
	// 说明用户知道自己在干什么，再列一堆别的网卡地址只会制造混乱。
	bindHost := a.cfg.addr
	if i := strings.LastIndex(bindHost, ":"); i >= 0 {
		bindHost = bindHost[:i]
	}
	allIface := bindHost == "" || bindHost == "0.0.0.0" || bindHost == "::" || bindHost == "[::]"

	var lanReviewURLs []string
	lanDLURL := ""
	if allIface {
		p := port
		if p == 0 {
			p = 8080
		}
		ips := lanIPv4s()
		for _, ip := range ips {
			lanReviewURLs = append(lanReviewURLs, fmt.Sprintf("http://%s:%d/review.html", ip, p))
		}
		if len(ips) > 0 {
			lanDLURL = fmt.Sprintf("http://%s:%d/download.html", ips[0], p)
			if !a.cfg.openDL && a.cfg.allowQueryToken {
				lanDLURL += "?t=" + a.token
			}
		}
	}

	a.urlMu.Lock()
	a.reviewURL = reviewURL
	a.downloadURL = downloadURL
	a.lanURLs = lanReviewURLs
	a.lanDLURL = lanDLURL
	a.urlMu.Unlock()
}

// publishURLsLocked 把地址交给网页Handler（/api/status 会用到 root，
// 其余字段留着给将来的控制台用），并写 urls.txt。
// 端口确定占住了才写 urls.txt，避免把没起来的这次的口令写进去、
// 覆盖掉正在跑的那个实例写进去的。
func (a *app) publishURLsLocked() {
	a.urlMu.RLock()
	reviewURL := a.reviewURL
	downloadURL := a.downloadURL
	lanLines := append([]string{}, a.lanURLs...)
	if a.lanDLURL != "" {
		lanLines = append(lanLines, a.lanDLURL)
	}
	a.urlMu.RUnlock()

	a.h.mu.Lock()
	a.h.reviewURL = reviewURL
	a.h.downloadURL = downloadURL
	a.h.lanURLs = lanLines
	a.h.mu.Unlock()

	writeURLFile(reviewURL, downloadURL, lanLines)
}

// ---------------------------------------------------------------- 启动流程

// printBanner 打印「地址 / 口令 / 局域网地址」这一段。
// console 版的老规矩：扫描必须在 banner 之后启动，否则控制台顺序会前后颠倒
// （"扫描完成"打在地址前面）。
func (a *app) printBanner() {
	a.urlMu.RLock()
	reviewURL := a.reviewURL
	downloadURL := a.downloadURL
	lanURLs := a.lanURLs
	lanDLURL := a.lanDLURL
	a.urlMu.RUnlock()

	log.Println("--------------------------------------------------")
	log.Printf("素材根目录: %s", displayPath(a.store.Root()))
	log.Printf("审阅页（只能标记）: %s", reviewURL)
	if a.cfg.openDL {
		log.Printf("下载页（可标记+下载）: %s  [未启用口令]", downloadURL)
	} else {
		log.Printf("下载页（可标记+下载）: %s", downloadURL)
		// 口令来源要说清楚（用户 2026-10-10 反馈）：
		// 双击 exe / 拖 exe 启动时**没传-token**，口令是随机生成的，
		// 日志里那串 24 位 hex 用户没输入过，看着像"虚假的口令"。
		// 这里明确区分「你指定的」与「随机生成的」，并告诉后者怎么改成自己指定。
		// F5-sec：日志/环形缓冲里的口令打掩码；完整口令只直接写控制台（本机用户可见）。
		// log.Printf 会同时进 stderr + medreview.log + /api/console 环形缓冲，不能带明文。
		fmt.Fprintf(os.Stderr, "下载口令（完整，仅本机控制台）: %s\n", a.token)
		if a.cfg.tokenGiven {
			log.Printf("下载口令: %s", maskToken(a.token))
		} else {
			log.Printf("下载口令: %s", maskToken(a.token))
			log.Println("  （完整口令见上方控制台输出；这是**本次随机生成**的，你没输入过它。）")
			log.Println("    想自己指定一个固定的，请改用随包的「启动审阅.bat」输入口令启动，")
			log.Println("    或把文件夹拖到 bat 图标上；也可直接带参数启动：")
			log.Println("      medreview.exe -root \"D:\\你的素材目录\" -token \"你的口令\"")
		}
	}
	hubURL := strings.TrimSuffix(reviewURL, "/review.html") + "/home.html"
	log.Printf("总入口（审阅/下载/仪表盘）: %s", hubURL)

	bindHost := a.cfg.addr
	if i := strings.LastIndex(bindHost, ":"); i >= 0 {
		bindHost = bindHost[:i]
	}
	allIface := bindHost == "" || bindHost == "0.0.0.0" || bindHost == "::" || bindHost == "[::]"
	log.Println("--------------------------------------------------")
	switch {
	case len(lanURLs) > 0:
		log.Println("局域网地址（手机连同一个 Wi-Fi 直接打开，记得横屏）：")
		for i, u := range lanURLs {
			log.Printf("  %d) %s", i+1, u)
		}
		log.Printf("  下载页: %s", lanDLURL)
		log.Println("  手机打不开？在 Windows 防火墙里放行本程序的「专用网络」入站。")
	case allIface:
		log.Println("未找到可用的局域网地址（确认电脑已连上 Wi-Fi 或有线网）。")
	default:
		p := 8080
		if a.ln != nil {
			if ta, ok := a.ln.Addr().(*net.TCPAddr); ok && ta.Port > 0 {
				p = ta.Port
			}
		}
		log.Printf("当前只监听了 %s，手机访问不到；要让手机也能用，请改成 -addr :%d", a.cfg.addr, p)
	}
	log.Println("--------------------------------------------------")
	log.Println("正在预检视频：编码能直接播的会跳过，播不了的才转码；")
	log.Println("全部就绪后会提示「启动成功」（期间上面的地址已经可以正常打开使用）。")
	log.Println("--------------------------------------------------")
}

// prepareCache 清掉上一轮留下的转码产物（除非 -vkeep）。
// 放在「占住端口之后」：双击第二次启动的那个"注定起不来"的实例不能把正在跑的缓存删掉。
func (a *app) prepareCache() {
	if err := a.videos.PrepareCache(a.cfg.vkeep); err != nil {
		log.Printf("清理转码缓存失败: %v", err)
	}
	if err := a.images.PrepareCache(); err != nil {
		log.Printf("清理图片预览缓存失败: %v", err)
	}
}

// startScan 按上次记录的 / 命令行给的根目录启动首轮扫描。
// 没有根目录就跑一轮空的预热，好让「启动成功」的提示照常出现。
func (a *app) startScan() {
	a.qc.Cancel() // 换目录/重扫：取消上一轮还在跑的质量检测
	startRoot := a.cfg.root
	if startRoot == "" {
		if saved := metaGet(a.db, "root_path"); saved != "" {
			startRoot = saved
		}
	}
	if startRoot != "" {
		if abs, aerr := filepath.Abs(startRoot); aerr == nil {
			a.store.SetRoot(abs)
		}
		if err := a.scanner.Start(startRoot); err != nil {
			log.Printf("启动时扫描 %s 失败: %v", startRoot, err)
			// 换电脑 / 移动了素材盘之后最常见的情况：记录里的老目录不在了。
			// 讲清楚三件事：数据没丢、老记录还在库里、指到新目录会自动接上
			// （相同相对路径 + 相同文件的标记自动保留，文件变了才会作废）。
			if errors.Is(err, errNotDir) || os.IsNotExist(err) {
				log.Println("上一次使用的素材目录现在不存在了（可能移动了硬盘 / 换了电脑 / 改了目录名）。")
				log.Println("放心：已审阅的记录都还保存在 medreview.db 里，一条没丢。")
				log.Println("重新指到新位置即可：把新的素材文件夹拖到启动器图标上重新打开，")
				log.Println("或在浏览器页面的「选择素材目录」里选新位置。相同文件的标记会自动接上。")
			}
			a.startWarmup()
		}
		return
	}
	a.startWarmup()
}

// server 造一个新的 http.Server。
// WriteTimeout 必须为 0：流式打包 80G 素材可能持续很久，设了会被掐断。
func (a *app) server() *http.Server {
	return &http.Server{
		Handler:           a.h.Routes(),
		ReadHeaderTimeout: 30 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       120 * time.Second,
	}
}

// serveBackground 把 HTTP 服务丢到后台 goroutine（gui 版主线程要给本地窗口让位）。
func (a *app) serveBackground() {
	a.netMu.Lock()
	defer a.netMu.Unlock()
	if a.ln == nil {
		return
	}
	if a.srv != nil {
		return // 已经在服务了（重复调用多半是配置重绑定后又调了一次）
	}
	ln := a.ln
	srv := a.server()
	a.srv = srv
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("服务退出: %v", err)
		}
	}()
}

// serveNow 阻塞在当前协程里服务（console 版用它）。
func (a *app) serveNow() error {
	a.netMu.Lock()
	ln := a.ln
	if ln == nil {
		a.netMu.Unlock()
		return errors.New("尚未绑定端口")
	}
	if a.srv == nil {
		a.srv = a.server()
	}
	srv := a.srv
	a.netMu.Unlock()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// ---------------------------------------------------------------- 视频预热

// startWarmup 预检 + 预转码全部视频：启动时、以及每次扫描完成后都会跑一轮。
// 换素材目录会先取消上一轮，免得两轮抢 CPU。
func (a *app) startWarmup() {
	a.warmMu.Lock()
	if a.closing.Load() {
		a.warmMu.Unlock()
		return
	}
	if a.warmCancel != nil {
		a.warmCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.warmCancel = cancel
	a.warmSeq++
	seq := a.warmSeq
	conc := warmWorkers(a.cfg.vjobs)
	if a.warmConc > 0 {
		conc = a.warmConc
	}
	a.warmWG.Add(1)
	a.warmMu.Unlock()

	go func() {
		defer a.warmWG.Done()
		a.videos.WarmUp(ctx, conc)
		if ctx.Err() != nil {
			return // 被下一轮取代了，不报"就绪"
		}
		st := a.videos.Warmup()
		log.Println("==================================================")
		if seq == 1 {
			log.Printf("启动成功 —— 视频已全部就绪（共 %d 个，本次转码 %d 个）", st.Total, st.Done)
		} else {
			log.Printf("视频已全部就绪（共 %d 个，本次转码 %d 个）", st.Total, st.Done)
		}
		log.Println("==================================================")
		if a.cfg.autoOpen && !a.openedBrowser.Load() && seq == 1 {
			a.openedBrowser.Store(true)
			a.urlMu.RLock()
			u := a.reviewURL // 默认打开审阅页（用户定稿），下载页从页面里切
			a.urlMu.RUnlock()
			openBrowser(u)
		}
	}()
}

// ---------------------------------------------------------------- 运行时改配置（本地窗口用）

// cleanupTemp 清空可再生的临时产物：视频转码产物 + 图片预览缓存（用户要求：关闭时自动清理）。
// 只删这些**可再生的缓存**，绝不动 medreview.db（审阅记录）和素材（全程只读）。
// 转码产物反正下次启动也会被 PrepareCache 清掉，关的时候清掉只是让磁盘早点腾出来。
func (a *app) cleanupTemp() {
	a.cleanupOnce.Do(func() {
		log.Printf("正在清理临时缓存（视频转码产物 / 图片预览缓存）...")
		if err := a.videos.Purge(); err != nil {
			log.Printf("清理视频转码缓存失败: %v", err)
		}
		if err := a.images.Purge(); err != nil {
			log.Printf("清理图片预览缓存失败: %v", err)
		}
		log.Printf("临时缓存已清理")
	})
}

// SetRoot 换素材根目录并重新扫描。
//
// 不需要重启服务：Store 只是换个根路径指针，Scanner 重扫一遍并把新路径持久化到
// meta（下次启动默认用它）。旧的标记还在库里，同路径会按 size/mtime 对上。
func (a *app) SetRoot(p string) error {
	if p == "" {
		return errors.New("目录为空")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return err
	}
	if st, serr := os.Stat(abs); serr != nil || !st.IsDir() {
		return fmt.Errorf("不是有效目录: %s", abs)
	}
	// 换素材目录 = 换了另一批文件，旧转码缓存全部作废。
	// 必须在 SetRoot / Start 之前做，且两条换根路径（本机窗口、/api/scan）共用本函数。
	if old := a.store.Root(); old != "" && old != abs {
		if a.videos != nil {
			if perr := a.videos.Purge(); perr != nil {
				log.Printf("清理转码缓存失败: %v", perr)
			}
		}
		if a.images != nil {
			if perr := a.images.Purge(); perr != nil {
				log.Printf("清理图片预览缓存失败: %v", perr)
			}
		}
	}
	a.store.SetRoot(abs)
	log.Printf("素材根目录已切换: %s", abs)
	a.qc.Cancel() // 换目录：取消上一轮质量检测
	// scanner.Start 内部会 cancel 并等旧轮次退出（BUG-1），这里排在最后。
	if err := a.scanner.Start(abs); err != nil {
		return err
	}
	return nil
}

// SetToken 换下载口令。
//
// 不需要重启：Handler 里的口令字段换掉即可，带 ?t= 的下载页地址跟着重算。
// 已经在浏览器里打开过的页面用的是旧口令（cookie/地址里的），需要重新打开新地址。
func (a *app) SetToken(t string) error {
	t = strings.TrimSpace(t)
	if t == "" {
		return errors.New("口令不能为空")
	}
	a.netMu.Lock()
	defer a.netMu.Unlock()

	a.token = t
	a.h.setToken(t)
	a.computeURLsLocked()
	a.publishURLsLocked()
	log.Printf("下载口令已更换: %s", maskToken(t))
	return nil
}

// NewToken 随机换一个新口令（本地窗口的「换一个」按钮）。
func (a *app) NewToken() (string, error) {
	t := randomToken()
	if err := a.SetToken(t); err != nil {
		return "", err
	}
	return t, nil
}

// Rebind 换监听地址（含端口），旧的连接会被掐掉。
func (a *app) Rebind(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("地址为空")
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("地址格式不对，应写成 :8080 或 0.0.0.0:8080 这样：%v", err)
	}

	a.netMu.Lock()
	defer a.netMu.Unlock()

	// 先把旧的停掉：Close 会连带关掉它自己持有的 listener
	if a.srv != nil {
		_ = a.srv.Close()
		a.srv = nil
	}
	if a.ln != nil {
		_ = a.ln.Close()
		a.ln = nil
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("无法监听 %s: %v", addr, err)
		if isAddrInUse(err) {
			return fmt.Errorf("端口已被占用，换一个（例如 :8081）")
		}
		return fmt.Errorf("监听失败: %v", err)
	}
	a.ln = ln
	a.cfg.addr = addr
	a.computeURLsLocked()
	a.publishURLsLocked()
	log.Printf("监听地址已切换: %s", addr)

	// 立刻把服务重新挂起来，不用等外部调用
	if a.srv == nil {
		srv := a.server()
		a.srv = srv
		go func() {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Printf("服务退出: %v", err)
			}
		}()
	}
	return nil
}

// status 给本地窗口用的一份快照。
type uiStatus struct {
	Root        string   `json:"root"`
	Addr        string   `json:"addr"`
	Token       string   `json:"token"`
	NoToken     bool     `json:"noToken"`
	ReviewURL   string   `json:"reviewURL"`
	DownloadURL string   `json:"downloadURL"`
	LANURLs     []string `json:"lanURLs"`
	LogPath     string   `json:"logPath"`
	FFmpeg      bool     `json:"ffmpeg"`
}

// Status 本地窗口拉状态用。
func (a *app) Status() uiStatus {
	a.urlMu.RLock()
	defer a.urlMu.RUnlock()
	lan := append([]string{}, a.lanURLs...)
	if a.lanDLURL != "" {
		lan = append(lan, a.lanDLURL)
	}
	return uiStatus{
		Root:        a.store.Root(),
		Addr:        a.cfg.addr,
		Token:       a.token,
		NoToken:     a.cfg.openDL,
		ReviewURL:   a.reviewURL,
		DownloadURL: a.downloadURL,
		LANURLs:     lan,
		LogPath:     a.logPath,
		FFmpeg:      a.videos.Available(),
	}
}
