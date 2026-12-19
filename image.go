package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ImageService 给大图生成一份低清晰度的 JPEG 预览并缓存，让审阅页加载得快。
//
// 设计与 VideoService 同构，但有两个关键差别：
//
//  1. **懒转码，不预热**。图片缩放是毫秒级~百毫秒级的（对比 HEVC 视频的一两分钟），
//     点开时现转完全来得及，没必要占用启动时间。
//  2. **产物默认跨启动保留**。一张预览几百 KB，清掉重转的等待远大于占用的磁盘；
//     只在「转码规格变了」和「换了素材根目录」时清空（PrepareCache / Purge）。
//
// 缓存键 = sha1(RelPath|Size|MTime|规格标签) —— 和视频一样，素材原地换了内容
// （scanner 已作废记录）或改了 -ires 都不会命中老产物。
//
// 出错兜底：任何转码失败都**回退给原文件**，绝不因为预览挂了把审阅页搞挂。
//
// EXIF 方向：手机竖拍的照片靠 EXIF orientation 标记显示为竖版。
// ffmpeg（9.x）转码时会自动把像素转正并抹掉 EXIF 标记（已实测：
// orientation=6 的 4000x1000 横图 → 输出 250x1000 竖图、左红右蓝变上红下蓝），
// 所以目标尺寸必须按「转正后的显示尺寸」算，否则会把竖图压扁。
// Go 标准库读不到 EXIF orientation，这里手写了一个最小的 JPEG APP1/TIFF 解析。
type ImageService struct {
	store     *Store
	dir       string // 缓存根目录（里面再分 iprev/）
	shortSide int    // 较小边封顶到这个值；0 = 一律原图（功能关闭）
	ffmpeg    string
	magick    string // ImageMagick 路径；用于 ffmpeg 解不开的格式（相机 RAW / HEIC / AVIF / JXL / PSD）

	// keyMu + keyLocks：同一张图的并发请求只转一次。
	// 条目带引用计数：只有最后一个持有者离开时才从 map 删除，避免旧实现
	// 「用完即 Delete」把别的 goroutine 刚拿到的新 mutex 删掉、导致同一图多锁并存。
	keyMu    sync.Mutex
	keyLocks map[string]*keyLockEntry

	tmpSeq uint64 // 转码临时文件全局唯一序号，避免并发/重试复用同名 .part 互相踩

	warmMu     sync.Mutex
	warmCancel context.CancelFunc // 换目录时取消上一轮预热

	hub      *Hub
	lastProc int64 // 节流：processed 事件广播至少相隔 1s
}

const imagePreviewDir = "iprev"

// keyLockEntry 一张图的转码锁 + 正在等待/持有的请求数。
type keyLockEntry struct {
	mu   sync.Mutex
	refs int
}

// acquireKey 取某张图的锁。refs++ 在锁 map 的全局 mutex 下完成，
// 因此从这一刻起该条目不会被任何其他释放者删除。
func (s *ImageService) acquireKey(k string) *keyLockEntry {
	s.keyMu.Lock()
	if s.keyLocks == nil {
		s.keyLocks = make(map[string]*keyLockEntry)
	}
	e, ok := s.keyLocks[k]
	if !ok {
		e = &keyLockEntry{}
		s.keyLocks[k] = e
	}
	e.refs++
	s.keyMu.Unlock()
	e.mu.Lock()
	return e
}

// releaseKey 先解锁图片本身的锁，再递减引用；refs 归零才删除条目。
func (s *ImageService) releaseKey(k string, e *keyLockEntry) {
	e.mu.Unlock()
	s.keyMu.Lock()
	e.refs--
	if e.refs <= 0 {
		delete(s.keyLocks, k)
	}
	s.keyMu.Unlock()
}

// NewImageService 创建图片预览服务。只建目录，不碰缓存内容 ——
// 清理统一走 PrepareCache（必须在端口占住之后调用，理由同视频那边的注释）。
func NewImageService(store *Store, cacheDir string, shortSide int, hub *Hub) (*ImageService, error) {
	s := &ImageService{store: store, dir: cacheDir, shortSide: shortSide, hub: hub,
		keyLocks: make(map[string]*keyLockEntry)}
	s.ffmpeg = findTool("ffmpeg")
	s.magick = findTool("magick")
	if shortSide <= 0 {
		log.Println("图片预览: 已关闭（-ires 0，一律原图）")
		return s, nil
	}
	if s.ffmpeg == "" {
		log.Println("图片预览: 未找到 ffmpeg —— 大图将直接给原文件（加载慢但不影响使用）")
		return s, nil
	}
	if s.magick == "" {
		log.Println("图片预览: 未找到 ImageMagick —— 相机 RAW / HEIC / AVIF / JXL / PSD 等格式将退回原文件（可能浏览器打不开）；放到 tools/imagemagick/magick.exe 即可启用")
	} else {
		log.Printf("图片预览: ImageMagick 就绪（相机 RAW / HEIC / AVIF / JXL / PSD 走它转码）")
	}
	log.Printf("图片预览: 就绪（较小边≤%d，点开时现转+缓存，原图可用「看原图」查看）", shortSide)
	return s, nil
}

func (s *ImageService) tag() string { return fmt.Sprintf("i%d", s.shortSide) }

func (s *ImageService) key(f *FileItem) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d|%s", f.RelPath, f.Size, f.MTime, s.tag())))
	return hex.EncodeToString(sum[:])
}

func (s *ImageService) outPath(f *FileItem) string {
	k := s.key(f)
	return filepath.Join(s.dir, imagePreviewDir, k[:2], k+".jpg")
}

func (s *ImageService) profileFile() string {
	return filepath.Join(s.dir, imagePreviewDir, ".profile")
}

// Preview 返回该图片应该给浏览器看的文件：要么转码产物，要么原文件。
// orig=true 表示直接给原文件（本来就够小 / 功能关闭 / 转码失败兜底）。
func (s *ImageService) Preview(ctx context.Context, f *FileItem) (path string, orig bool, err error) {
	return s.preview(ctx, f, true)
}

// fileExists 报告路径上是否有一个非空的常规文件。
// 专门用来判断「预览缓存是否真的就绪」—— 只 os.Stat 存在是不够的，
// 转码中途被杀会留下 0 字节的半成品，那不是可用的缓存。
func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Size() > 0
}

// QCSource 返回给 QC 检测器用的文件路径，**优先复用已有的预览缓存**。
//
// 为什么复用（省掉一整轮重复解码）：
//
//	相机 RAW（CR3/NEF/ARW…）这类文件 ffmpeg 解不开，只有 ImageMagick 能解，
//	而解码RAW 本身就是整条链路里最贵的一步（36MB 文件、Q16 解码峰值上百 MB）。
//	预览转码（transcodeMagick）和 QC 的analyzePath 原本**各解一遍同一个文件**，
//	只是输出尺寸不同（预览 1600px / QC 2000px）—— 纯重复劳动。
//
//	现在 QC 直接拿预览缓存（1600px），省掉第二次 magick 解码。
//	代价：QC 的 blur/noise 判据作用在 1600px 而非 2000px 上，灵敏度略降。
//	这是可接受的 —— 那两个阈值本来就要求留 2~3 倍余量、宁漏勿滥，
//	用略低分辨率做判据不会突然误杀大片好照片。
//
// 返回值语义与 analyzePath 一致：
//   - 返回预览缓存路径 → 直接用（调用方**不要删**，那是共享缓存）；
//   - 返回 ("", false, nil) → 该格式需要转码但转不出来（跳过，不是判损坏）；
//   - 返回 (abs, true, nil) → 无需转码，直接用原文件（调用方**不要删**）。
func (s *ImageService) QCSource(ctx context.Context, f *FileItem) (path string, owned bool, err error) {
	fd, ok := formatOf(strings.ToLower(filepath.Ext(f.RelPath)))
	if !ok || fd.Decoder != decMagick {
		// ffmpeg 能直接解的格式：根本不需要转码，用原文件即可
		// （视频走这条路，图片里只有 decFFmpeg 那一类）。
		return "", false, nil
	}
	// 预览缓存已就绪 → 直接复用，这是省算力的主路径。
	if p := s.outPath(f); fileExists(p) {
		return p, false, nil
	}
	// 还没有预览缓存：现转一份。转完顺手**写进预览缓存**，
	// 这样用户之后点开这张图时不用再转一次（两边各省一次）。
	abs := s.store.absPath(f.RelPath)
	if _, _, perr := s.preview(ctx, f, false); perr != nil {
		return "", false, perr
	}
	if p := s.outPath(f); fileExists(p) {
		return p, false, nil
	}
	// preview 没能产出缓存（理论上不该发生），退回原文件让 QC 尽力一试。
	return abs, false, nil
}

// preview 是 Preview 的实现体。logFail=false 时不打印转码失败日志（预热路径用，
// 损坏文件每进一次目录都会试一次，打日志就是刷屏；反正兜底是回退原图）。
func (s *ImageService) preview(ctx context.Context, f *FileItem, logFail bool) (path string, orig bool, err error) {
	src := s.store.absPath(f.RelPath)
	if s.shortSide <= 0 {
		return src, true, nil
	}

	ext := strings.ToLower(filepath.Ext(f.RelPath))
	fd, knownFmt := formatOf(ext)
	// magick 格式：ffmpeg/Go 都解不开，必须走 ImageMagick 先转成 JPEG。
	// 没装 magick 就优雅降级给原文件（浏览器多半打不开，但不至于把审阅页搞挂）。
	useMagick := knownFmt && fd.Decoder == decMagick

	out := s.outPath(f)
	if _, serr := os.Stat(out); serr == nil {
		return out, false, nil // 缓存命中
	}

	// 同一张图并发请求时只让一个去转，其余的等它出结果再查缓存。
	// BUG-4：用引用计数条目，避免"用完即删"把后来者刚拿到的新锁删掉。
	k := s.key(f)
	lock := s.acquireKey(k)
	defer s.releaseKey(k, lock)

	// 拿到锁后再查一次缓存（排队等来的请求大概率直接命中）
	if _, serr := os.Stat(out); serr == nil {
		return out, false, nil
	}

	if useMagick {
		if s.magick == "" {
			return src, true, nil // 没装 magick，降级给原文件
		}
		if terr := s.transcodeMagick(ctx, src, out); terr != nil {
			if logFail {
				log.Printf("图片预览: %s (ImageMagick) 转码失败，回退原图: %v", f.RelPath, terr)
			}
			return src, true, nil
		}
		s.markProcessed(f.ID)
		return out, false, nil
	}

	// 其余走 ffmpeg（含 Go 解不开但 ffmpeg 能解的格式，由 fit-in-box 自己算尺寸）。
	if s.ffmpeg == "" {
		return src, true, nil
	}
	dispW, dispH, known := imageDisplaySize(src)
	targetW, targetH, need := 0, 0, false
	if known {
		targetW, targetH, need = imgTargetSize(dispW, dispH, s.shortSide)
	} else {
		// Go 解不开但 ffmpeg 能解（WEBP 等）：浏览器多半也放不了，顺手转成 JPEG，
		// 交给 ffmpeg 的 fit-in-box 过滤器自己算尺寸（只缩小不放大）。
		need = true
	}
	if !need {
		return src, true, nil
	}
	if terr := s.transcode(ctx, src, out, targetW, targetH, known); terr != nil {
		if logFail {
			log.Printf("图片预览: %s 转码失败，回退原图: %v", f.RelPath, terr)
		}
		return src, true, nil
	}
	s.markProcessed(f.ID)
	return out, false, nil
}

// markProcessed 标记已生成可浏览预览，并在成功后广播 processed 事件（供仪表盘异步刷新）。
func (s *ImageService) markProcessed(id int64) {
	if err := s.store.MarkProcessed(id); err != nil {
		log.Printf("图片预览: 标记 processed 失败 id=%d: %v", id, err)
		return
	}
	s.broadcastProcessed()
}

// broadcastProcessed 以约 1s 节流广播一次 processed 事件，避免预热期间海量浏览把事件流打爆。
func (s *ImageService) broadcastProcessed() {
	if s.hub == nil {
		return
	}
	now := time.Now().UnixNano()
	if now-atomic.LoadInt64(&s.lastProc) < int64(time.Second) {
		return
	}
	if atomic.CompareAndSwapInt64(&s.lastProc, atomic.LoadInt64(&s.lastProc), now) {
		s.hub.Broadcast("processed", map[string]any{})
	}
}

// WarmFolder 预热一个目录层（见 warm）。
func (s *ImageService) WarmFolder(folderID int64) { s.warm([]int64{folderID}) }

// WarmFolders 同时预热多个目录层（「含父目录」时用：本层 + 上一层）。
func (s *ImageService) WarmFolders(ids ...int64) { s.warm(ids) }

// warm 在后台预热若干目录层里的全部图片（进入目录 / 翻页时由 handleFiles 触发，
// 与视频的启动预热不同：图片按目录粒度、进了才转）。缓存已命中的直接跳过；
// 换目录（新一轮预热）会取消上一轮没跑完的。
func (s *ImageService) warm(folderIDs []int64) {
	if s.shortSide <= 0 || s.ffmpeg == "" {
		return
	}
	s.warmMu.Lock()
	if s.warmCancel != nil {
		s.warmCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.warmCancel = cancel
	s.warmMu.Unlock()

	var files []FileItem
	for _, fid := range folderIDs {
		fs, err := s.store.FolderImages(fid)
		if err != nil {
			continue
		}
		files = append(files, fs...)
	}
	if len(files) == 0 {
		return
	}
	var todo []FileItem
	for i := range files {
		f := files[i]
		if _, serr := os.Stat(s.outPath(&f)); serr == nil {
			continue // 缓存已就绪
		}
		todo = append(todo, f)
	}
	if len(todo) == 0 {
		return
	}
	log.Printf("图片预览: 开始预热（待转 %d 张 / 共 %d 张）", len(todo), len(files))

	// 并发度接入全局负载预算（loadbudget.go）：与视频预热共用额度，
	// 两边各开 3 的��话就是 6 个重负载进程在 8 核上互踩，网页请求全被拖慢。
	workers := bgSlots()
	// 图片转码很快（毫秒级~百毫秒级），至少给 2 个，别让预热退化成串行。
	if workers < 2 {
		workers = 2
	}

	// 用固定 worker 池逐个取，而不是「每张图一个 goroutine 再抢 sem」：
	// 几百张图 = 几百个 goroutine 同时创建，光调度开销就够卡一下了。
	queue := make(chan FileItem)
	var wg sync.WaitGroup
	var conv int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 注册进全局预算，让视频转码知道图片这边占了多少额度。
			enterJob()
			defer leaveJob()
			for f := range queue {
				if ctx.Err() != nil {
					return
				}
				if _, orig, perr := s.preview(ctx, &f, false); perr == nil && !orig {
					atomic.AddInt64(&conv, 1)
				}
			}
		}()
	}
	go func() {
		defer close(queue)
		for i := range todo {
			if ctx.Err() != nil {
				return
			}
			select {
			case queue <- todo[i]:
			case <-ctx.Done():
				return
			}
		}
	}()
	wg.Wait()
	if ctx.Err() == nil {
		log.Printf("图片预览: 预热完成（本轮转码 %d 张）", atomic.LoadInt64(&conv))
	}
}

// transcode 把 src 缩放后写成 out（JPEG q≈85）。known=true 时用精确目标尺寸；
// false 时用 fit-in-box 过滤器（配合 min() 防止小图被放大）。
//
// 健壮性设计（消除「间歇性环境干扰」）：
//  1. **ffmpeg 运行期**偶发被外部环境（杀软实时扫描 / 沙箱写限制）以
//     "Permission denied"（EACCES）拒绝写 .part。这是瞬时干扰、不是真错误，
//     仅对「权限被拒」类错误重试（源损坏 / 参数错等真错误立即返回，不重试）。
//  2. **rename 落盘期**偶发报 "The system cannot find the file specified"——
//     杀软在那一瞬锁住刚写好的 .part，导致 rename 看不到源。改用 moveFileWithRetry：
//     多次重试 rename，仍失败则退化为 copy+remove 兜底，彻底消掉这条抖动。
//  3. **临时名全局唯一**（s.tmpSeq 原子自增）：不同图片、同一图片的不同重试批次
//     永远不共用文件名，避免并发/重试时同名 .part 互相踩、互相锁。
func (s *ImageService) transcode(ctx context.Context, src, out string, w, h int, known bool) error {
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	// 线程限流（与视频转码同一个道理，见 loadbudget.go）：ffmpeg 默认吃满所有核，
	// 几个图片预热并发叠上视频转码就把机器打满，网页请求跟着卡。
	baseArgs := []string{"-y", "-v", "error", "-i", src,
		"-threads", strconv.Itoa(transcodeThreads(int(activeJobs.Load())))}
	if known {
		baseArgs = append(baseArgs, "-vf", fmt.Sprintf("scale=%d:%d", w, h))
	} else {
		baseArgs = append(baseArgs, "-vf",
			fmt.Sprintf("scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease", s.shortSide, s.shortSide))
	}

	// 跑一次 ffmpeg，仅对「瞬时权限被拒」重试。成功返回产物在 tmp（由调用方负责清理）。
	runFFmpeg := func(tmp string) error {
		const runAttempts = 3
		var lastErr error
		for r := 0; r < runAttempts; r++ {
			_ = os.Remove(tmp) // 跑前清掉任何残留，保证从干净状态开始
			cmdArgs := append(baseArgs, "-frames:v", "1", "-q:v", "3", "-f", "image2", tmp)
			cmd := exec.CommandContext(ctx, s.ffmpeg, cmdArgs...)
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf
			if err := cmd.Run(); err != nil {
				lastErr = fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(errBuf.String()))
				msg := strings.ToLower(errBuf.String())
				if strings.Contains(msg, "permission denied") || strings.Contains(msg, "denied") {
					if r+1 < runAttempts {
						log.Printf("图片预览: 转码被环境瞬时拒绝（Permission denied），第 %d 次重试", r+1)
						time.Sleep(time.Duration(r+1) * 250 * time.Millisecond)
						continue
					}
				}
				return lastErr
			}
			return nil
		}
		return lastErr
	}

	const maxAttempts = 2 // 落盘兜底后再整体重试一次（用全新临时名）
	var lastErr error
	var tmps []string
	defer func() {
		for _, t := range tmps {
			_ = os.Remove(t)
		}
	}()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		tmp := fmt.Sprintf("%s.part.%d", out, atomic.AddUint64(&s.tmpSeq, 1))
		tmps = append(tmps, tmp)
		if err := runFFmpeg(tmp); err != nil {
			lastErr = err
			return lastErr // ffmpeg 真错误（或权限拒绝重试耗尽）直接返回，不重试
		}
		if err := moveFileWithRetry(tmp, out); err != nil {
			lastErr = err
			if attempt+1 < maxAttempts {
				log.Printf("图片预览: 转码产物落盘失败（%v），换新临时名重试", err)
				time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
				continue
			}
			return lastErr
		}
		return nil
	}
	return lastErr
}

// transcodeMagick 用 ImageMagick 把 ffmpeg/Go 解不开的格式（相机 RAW / HEIC / AVIF /
// JXL / PSD）先转成小边 ≤ shortSide 的 JPEG。Go 解不开这些格式，拿不到原始尺寸，
// 所以交给 magick 的 fit-in-box 过滤器自己算（只缩小不放大）。
//
// 失败处理：调用方（preview）会把它当成「转码失败」回退原文件，这里只负责尽力转、
// 并清理临时文件，不自行决定降级策略。
//
// 为什么必须重试（与上面 transcode 的 ffmpeg 路径同理）：相机 RAW 单文件就有 30~40MB，
// Q16 解码 6000×4000 峰值内存上百 MB，临时 JPEG 又是刚落盘的新文件 —— 杀软实时扫描它、
// 或瞬时文件锁，都可能让 magick 偶发失败。而且 **magick 失败时 stderr 常常是空的**，
// 只有一个 exit status 1（错误没刷到 stderr），没法像 ffmpeg 那样按 "Permission denied"
// 精确判断，只能像 ffmpeg 路径那样对「任何失败」做有限次退避重试：
// 抖动是偶发的，重试一次通常就成了；真失败（文件损坏/格式不支持）重试也只是多花几百 ms。
func (s *ImageService) transcodeMagick(ctx context.Context, src, out string) error {
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	const maxAttempts = 3 // 与 ffmpeg 路径对齐：抖动重试，真失败快速放弃
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		// 临时文件必须带 .jpg 扩展名：magick 靠输出扩展名推断格式，
		// 无扩展名时写不出内容（实测产物 0 字节）。每次重试用全新名字，
		// 避免上次的残留被当成半成品。最终由 moveFileWithRetry 改名成 out（也是 .jpg）。
		tmp := fmt.Sprintf("%s.part.%d.jpg", out, atomic.AddUint64(&s.tmpSeq, 1))
		// -auto-orient 转正 EXIF 方向（相机 RAW / 手机 HEIC 常见竖拍横存）；
		// -resize "NxN>" 只在比 N 大时才缩，保持比例；-quality 85 够预览用。
		args := []string{
			src, "-auto-orient",
			"-resize", fmt.Sprintf("%dx%d>", s.shortSide, s.shortSide),
			"-quality", "85",
			tmp,
		}
		cmd := exec.CommandContext(ctx, s.magick, args...)
		// magick 要靠 MAGICK_HOME 定位同目录的配置 xml/icc（内嵌释放时尤其依赖，见 magick_embed.go）
		cmd.Env = magickEnv(filepath.Dir(s.magick))
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		err := cmd.Run()
		if err == nil {
			// magick 偶发「exit 0 却写不出内容」，必须校验产物真的存在且非 0 字节，
			// 否则空图会被当成合法预览缓存下来（后续表现为空白预览）。
			// ⚠️ 顺序要紧：先 stat 校验、再 move，最后才清理 —— 反过来会把产物自己删掉。
			st, statErr := os.Stat(tmp)
			switch {
			case statErr != nil:
				lastErr = fmt.Errorf("magick: 未产出预览文件: %v", statErr)
			case st.Size() == 0:
				lastErr = fmt.Errorf("magick: 产出 0 字节预览文件")
			default:
				if mvErr := moveFileWithRetry(tmp, out); mvErr != nil {
					lastErr = mvErr
				} else {
					return nil // tmp 已被 moveFileWithRetry 挪走
				}
			}
		} else {
			lastErr = fmt.Errorf("magick: %v: %s", err, strings.TrimSpace(errBuf.String()))
		}
		_ = os.Remove(tmp) // 失败路径清掉本次临时文件（成功路径已挪走，这里是 no-op）
		if ctx.Err() != nil {
			return lastErr // 整个预热被取消（换根目录/退出），别再重试
		}
		if attempt+1 < maxAttempts {
			log.Printf("图片预览: %s 经 ImageMagick 转码失败（%v），第 %d 次重试",
				filepath.Base(src), lastErr, attempt+1)
			time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
		}
	}
	return lastErr
}

// moveFileWithRetry 把 src 原子落盘到 dst，专门消化「rename 偶发找不到源」的瞬时抖动：
//   - 先尝试 os.Rename，失败就短间隔重试几次（杀软锁通常几百 ms 内释放）；
//   - 重试前确认 src 还在（确认真的丢了再放弃，而不是盲目重试）；
//   - 仍失败退化为 copyFile + remove 兜底（跨分区 / 权限特殊的场景也能落盘）。
func moveFileWithRetry(src, dst string) error {
	const maxRename = 4
	var lastErr error
	for i := 0; i < maxRename; i++ {
		if err := os.Rename(src, dst); err == nil {
			return nil
		} else {
			lastErr = err
		}
		// 源还在就值得再试；源真没了说明写入失败，别空转
		if _, serr := os.Stat(src); serr != nil {
			return serr
		}
		time.Sleep(time.Duration(i+1) * 200 * time.Millisecond)
	}
	// 兜底：拷贝代替 rename（慢一点但稳）
	if err := copyImageFile(src, dst); err != nil {
		return fmt.Errorf("rename 失败(%v) 且 copy 兜底也失败: %w", lastErr, err)
	}
	_ = os.Remove(src)
	return nil
}

// copyImageFile 逐字节拷贝并保留目标为临时写入完成后的成品（覆盖写）。
func copyImageFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// PrepareCache 处理上一轮留下的图片预览缓存。
// 与视频不同：图片产物**默认保留复用**（文件小、重转费时间），只清 .part 残渣；
// 规格变了（-ires 改过）才整体清空。
func (s *ImageService) PrepareCache() error {
	d := filepath.Join(s.dir, imagePreviewDir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	tag := s.tag()
	old := ""
	if b, err := os.ReadFile(s.profileFile()); err == nil {
		old = strings.TrimSpace(string(b))
	}
	if old == tag {
		// 规格没变：只清转码中途留下的 .part 残渣
		partFiles, _ := filepath.Glob(filepath.Join(d, "*", "*.part"))
		for _, p := range partFiles {
			os.Remove(p)
		}
		return nil
	}
	if old != "" {
		log.Printf("图片预览: 分辨率从 %s 改为 %s，清空旧缓存", old, tag)
	}
	if err := s.purgeDir(d); err != nil {
		return err
	}
	return os.WriteFile(s.profileFile(), []byte(tag), 0o644)
}

// Purge 清空全部图片预览缓存（换素材根目录时调用，与视频缓存同一条规则）。
func (s *ImageService) Purge() error {
	d := filepath.Join(s.dir, imagePreviewDir)
	if err := s.purgeDir(d); err != nil {
		return err
	}
	return os.WriteFile(s.profileFile(), []byte(s.tag()), 0o644)
}

func (s *ImageService) purgeDir(d string) error {
	entries, err := os.ReadDir(d)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		p := filepath.Join(d, e.Name())
		if strings.HasPrefix(e.Name(), ".") {
			continue // 保留 .profile
		}
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return nil
}

// imageDisplaySize 返回图片「转正后」的显示尺寸。
// JPEG 会解析 EXIF orientation（5/6/7/8 表示宽高互换）；其余格式按原始尺寸。
// 解不开返回 known=false（可能是 HEIC/WEBP/损坏文件）。
func imageDisplaySize(path string) (w, h int, known bool) {
	fh, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer fh.Close()
	cfg, _, err := image.DecodeConfig(fh)
	if err != nil {
		return 0, 0, false
	}
	w, h = cfg.Width, cfg.Height
	if strings.EqualFold(filepath.Ext(path), ".jpg") || strings.EqualFold(filepath.Ext(path), ".jpeg") {
		if o := jpegOrientation(path); o >= 5 && o <= 8 {
			w, h = h, w
		}
	}
	return w, h, true
}

// imgTargetSize 按「较小边封顶」算预览尺寸：横屏缩高、竖屏缩宽，已经不超上限的不放大。
// 与视频那边的 transcodeProfile.targetSize 同一算法，但没有偶数对齐（JPEG 不需要）。
func imgTargetSize(srcW, srcH, shortSide int) (w, h int, need bool) {
	if srcW <= 0 || srcH <= 0 || shortSide <= 0 {
		return srcW, srcH, false
	}
	short := srcW
	if srcH < srcW {
		short = srcH
	}
	if short <= shortSide {
		return srcW, srcH, false
	}
	ratio := float64(shortSide) / float64(short)
	w = int(math.Round(float64(srcW) * ratio))
	h = int(math.Round(float64(srcH) * ratio))
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	return w, h, true
}

// jpegOrientation 从 JPEG 的 EXIF（APP1 段 → TIFF IFD0）里读 orientation 标记（0x0112）。
// 只找第一个 APP1，解析不出返回 1（=正常方向）。PNG/GIF 几乎不用 EXIF 方向，不处理。
func jpegOrientation(path string) int {
	// 只读开头一小段：EXIF（APP1）一定在 JPEG 头部，没必要把几十 MB 的原图整个读进内存 ——
	// 预热是 3 并发，以前等于同时把 3 张大图全量读进来。
	b, err := readFileHead(path, 256*1024)
	if err != nil {
		return 1
	}
	// JPEG 结构：FFD8 开头，然后是一串 FFxx 段
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(b) {
		if b[pos] != 0xFF {
			return 1
		}
		marker := b[pos+1]
		if marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			pos += 2 // 无长度字段的段
			continue
		}
		if pos+4 > len(b) {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(b[pos+2 : pos+4]))
		if segLen < 2 || pos+2+segLen > len(b) {
			return 1
		}
		seg := b[pos+4 : pos+2+segLen]
		if marker == 0xE1 && len(seg) > 6 && string(seg[:6]) == "Exif\x00\x00" {
			return exifOrientation(seg[6:])
		}
		if marker == 0xDA { // 扫描数据开始，后面不再是段结构
			return 1
		}
		pos += 2 + segLen
	}
	return 1
}

// readFileHead 只读文件开头 n 字节（文件不足 n 就全读）。
// 给 EXIF 方向解析用：它只需要 JPEG 的头，不该为读几百字节去打开几十 MB 的文件。
func readFileHead(path string, n int) ([]byte, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	buf := make([]byte, n)
	got, err := io.ReadFull(fh, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	return buf[:got], nil
}

// exifOrientation 在 TIFF 数据里找 IFD0 的 orientation 条目。
func exifOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var bo binary.ByteOrder = binary.LittleEndian
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifd0 := int(bo.Uint32(tiff[4:8]))
	if ifd0 <= 0 || ifd0+2 > len(tiff) {
		return 1
	}
	n := int(bo.Uint16(tiff[ifd0 : ifd0+2]))
	for i := 0; i < n; i++ {
		off := ifd0 + 2 + i*12
		if off+12 > len(tiff) {
			return 1
		}
		if bo.Uint16(tiff[off:off+2]) == 0x0112 {
			v := bo.Uint16(tiff[off+8 : off+10])
			if v >= 1 && v <= 8 {
				return int(v)
			}
			return 1
		}
	}
	return 1
}
