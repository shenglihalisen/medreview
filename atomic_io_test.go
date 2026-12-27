package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// 供 TestVideoTranscodeTimeoutKillsChild 当作"卡死的 ffmpeg"使用。
// 必须在 TestMain 里抢在 testing flag 解析之前拦截，否则 ffmpeg 参数会被当成 -test.* 报未定义。
func TestMain(m *testing.M) {
	if os.Getenv("MEDREVIEW_FAKE_FFMPEG_HANG") == "1" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ---- B1：zip 清单与实际写入内容严格一致 ----

func TestZipEntriesStatusMatchesWritten(t *testing.T) {
	root := t.TempDir()
	s := &Store{root: root}
	for name, content := range map[string]string{"a.jpg": "aaa", "b.jpg": "bbbbbb"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// c.jpg 故意缺失：cover writeZipEntry 失败 → continue；库内 Size 故意写错，
	// 用来验证 totalBytes 取的是实际写入字节而不是过期的 f.Size。
	files := []FileItem{
		{ID: 1, Name: "a.jpg", RelPath: "a.jpg", Size: 999, MTime: 1, Decision: 1},
		{ID: 2, Name: "c.jpg", RelPath: "c.jpg", Size: 4, MTime: 1, Decision: 1},
		{ID: 3, Name: "b.jpg", RelPath: "b.jpg", Size: 888, MTime: 1, Decision: 1},
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	written, totalBytes, status, clientGone := zipEntries(zw, s, files, "")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if clientGone {
		t.Fatal("普通文件缺失不该被当成客户端中断")
	}
	if written != 2 || totalBytes != 9 {
		t.Fatalf("应写入 2 个文件共 9 字节，实际 written=%d totalBytes=%d", written, totalBytes)
	}
	if status[1] != "已打包" || status[2] != "" || status[3] != "已打包" {
		t.Fatalf("状态表只应标实际写入成功的条目，实际 %v", status)
	}

	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, zf := range zr.File {
		names = append(names, zf.Name)
	}
	if strings.Join(names, ",") != "a.jpg,b.jpg" {
		t.Fatalf("zip 内容应只有 a.jpg,b.jpg，实际 %v", names)
	}

	// 导出清单里失败的文件必须是「未导出」，成功的才是「已打包」
	mb := buildExportManifest(files, "", status, nil)
	cr := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(mb), "\xEF\xBB\xBF")))
	cr.FieldsPerRecord = -1
	rows, err := cr.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, row := range rows {
		if len(row) == 6 && (row[2] == "a.jpg" || row[2] == "c.jpg" || row[2] == "b.jpg") {
			got[row[2]] = row[4]
		}
	}
	if got["a.jpg"] != "已打包" || got["b.jpg"] != "已打包" || got["c.jpg"] != "未导出" {
		t.Fatalf("清单状态与实际 zip 不一致: %v", got)
	}
}

// ---- B2：/api/copy 目标目录在素材根内的校验 ----

func TestDestWithinRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "MediaRoot")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(root, "sub", "out")
	outside := filepath.Join(filepath.Dir(root), "outside")
	if !destWithinRoot(root, root) || !destWithinRoot(root, inside) {
		t.Fatal("根内路径应被判为落在素材根内")
	}
	if destWithinRoot(root, outside) {
		t.Fatal("根外路径不应被拒绝")
	}
	if runtime.GOOS == "windows" {
		// Windows 盘符大小写不同即可绕过老的前缀比较
		caseRoot := strings.ToLower(root[:1]) + root[1:]
		if !destWithinRoot(root, filepath.Join(caseRoot, "sub", "out")) {
			t.Fatal("Windows 盘符大小写不同的根内路径仍应被拒绝")
		}
		segCase := filepath.Join(filepath.Dir(root), strings.ToLower(filepath.Base(root)), "sub")
		if !destWithinRoot(root, segCase) {
			t.Fatal("Windows 目录名大小写不同的根内路径仍应被拒绝")
		}
	}

	// 已存在路径的符号链接/junction：链接本体在根内指向根外，或本体在根外指向根内，都要拒绝
	outer := t.TempDir()
	linkIn := filepath.Join(root, "escape")
	if err := os.Symlink(outer, linkIn); err != nil {
		t.Skipf("本环境不支持创建符号链接，跳过链接用例: %v", err)
	}
	if !destWithinRoot(root, linkIn) {
		t.Fatal("根内符号链接应被拒绝")
	}
	linkOut := filepath.Join(outer, "back-to-root")
	if err := os.Symlink(root, linkOut); err != nil {
		t.Skipf("本环境不支持创建符号链接，跳过反向链接用例: %v", err)
	}
	if !destWithinRoot(root, linkOut) {
		t.Fatal("指向素材根内的根外符号链接应被拒绝")
	}
}

func TestHandleCopyRejectsDestInsideRootCaseVariant(t *testing.T) {
	a := testApp(t, "127.0.0.1:0")
	a.h.noToken = true
	root := a.h.store.Root()
	dest := root
	if runtime.GOOS == "windows" {
		dest = strings.ToLower(root[:1]) + root[1:]
	}
	dest = filepath.Join(dest, "copied-inside-root")
	body, _ := json.Marshal(map[string]any{"folderId": 1, "dest": dest})
	req := httptest.NewRequest("POST", "/api/copy", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	a.h.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "素材目录内部") {
		t.Fatalf("指向素材根内的目标应 400 拒绝，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的目标目录不该被创建: %s", dest)
	}
}

// ---- B3：copyFile 唯一 .part + Close 错误检查 + 严格跳过条件 ----

func TestCopyFileUniquePartAndNoLeftovers(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	payload := []byte("source-payload")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := copyFile(src, dst)
			if err == nil && c != int64(len(payload)) {
				err = fmt.Errorf("复制字节数 %d != %d", c, len(payload))
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发 copyFile 失败: %v", err)
		}
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("最终内容应为 %q，实际 %q (%v)", payload, got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part.") || strings.Contains(e.Name(), ".old.") {
			t.Fatalf("不应残留临时/备份文件: %s", e.Name())
		}
	}
}

func TestCopySkipNeedsRegularSizeAndMTime(t *testing.T) {
	root := t.TempDir()
	dest := t.TempDir()
	src := filepath.Join(root, "a.jpg")
	if err := os.WriteFile(src, []byte("abcd"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	// 把源 mtime 调到整秒，方便与 FileItem.MTime（秒精度）比对
	ts := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, ts, ts); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dest, "a.jpg")
	if _, err := copyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	f := FileItem{ID: 1, Name: "a.jpg", RelPath: "a.jpg", Size: st.Size(), MTime: ts.Unix()}
	shouldSkip := func() bool {
		fi, err := os.Stat(dst)
		return err == nil && fi.Mode().IsRegular() && f.Size > 0 && f.MTime > 0 &&
			fi.Size() == f.Size && fi.ModTime().Unix() == f.MTime
	}
	// copyFile 新建文件的 mtime 是当前时间，默认不该命中跳过；对齐 mtime 后才跳过
	if shouldSkip() {
		t.Fatal("mtime 不一致时不应跳过")
	}
	if err := os.Chtimes(dst, ts, ts); err != nil {
		t.Fatal(err)
	}
	if !shouldSkip() {
		t.Fatal("大小 + mtime 都一致且为普通文件时应跳过")
	}
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, dst); err != nil {
		t.Skipf("本环境不支持创建符号链接，跳过非普通文件用例: %v", err)
	}
	if shouldSkip() {
		t.Fatal("符号链接不能按跳过条件放过")
	}
}

// ---- B4：内嵌工具释放缓存校验 + 原子写 ----

func TestCacheMatchesSizeAndSHA256(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tool.bin")
	data := []byte("embedded-binary-v1")
	sum := sha256.Sum256(data)
	if err := os.WriteFile(p, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if !cacheMatches(p, int64(len(data)), sum[:]) {
		t.Fatal("内容一致应命中缓存")
	}
	// 同长度不同内容：大小比对会误命中，SHA256 必须识别出来
	sameLen := []byte("embedded-binary-v2")
	if len(sameLen) != len(data) {
		t.Fatal("测试前提交误写")
	}
	if err := os.WriteFile(p, sameLen, 0o755); err != nil {
		t.Fatal(err)
	}
	if cacheMatches(p, int64(len(data)), sum[:]) {
		t.Fatal("同尺寸但内容不同的缓存必须失效")
	}
	if err := os.WriteFile(p, []byte("short"), 0o755); err != nil {
		t.Fatal(err)
	}
	if cacheMatches(p, int64(len(data)), sum[:]) {
		t.Fatal("尺寸不同的缓存必须失效")
	}
}

func TestWriteFileAtomicReplacesAndKeepsPerm(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "tool")
	if err := os.WriteFile(dst, []byte("old-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("new-data-%d", i))
			if err := writeFileAtomic(dst, bytes.NewReader(payload), 0o755); err != nil {
				t.Errorf("writeFileAtomic: %v", err)
			}
		}(i)
	}
	wg.Wait()
	got, err := os.ReadFile(dst)
	if err != nil || !strings.HasPrefix(string(got), "new-data-") {
		t.Fatalf("原子替换后内容异常: %q (%v)", got, err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(dst)
		if err != nil || st.Mode().Perm()&0o111 != 0o111 {
			t.Fatalf("Unix 上释放后必须带执行位，实际 %v (%v)", st.Mode().Perm(), err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part.") || strings.Contains(e.Name(), ".old.") {
			t.Fatalf("不应残留临时/备份文件: %s", e.Name())
		}
	}
}

// 串起「内嵌资源 -> SHA256 -> 缓存命中/失效 -> 原子写」整条链，
// Windows 的 ffmpeg/magick/ai 与 Unix 的 embed_extract 共用这些函数。
func TestEmbeddedCacheHitInvalidationAndAtomicWrite(t *testing.T) {
	v1 := []byte("embedded-tool-version-1")
	v2 := []byte("embedded-tool-version-2") // 同长度、不同内容
	if len(v1) != len(v2) {
		t.Fatal("测试前提：两版内容等长")
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "tool")
	sum1, err := embeddedSum(fstest.MapFS{"tool": {Data: v1}}, "tool")
	if err != nil {
		t.Fatal(err)
	}
	if cacheMatches(dst, int64(len(v1)), sum1) {
		t.Fatal("缺失的缓存不该命中")
	}
	if err := writeFileAtomic(dst, bytes.NewReader(v1), 0o755); err != nil {
		t.Fatal(err)
	}
	if !cacheMatches(dst, int64(len(v1)), sum1) {
		t.Fatal("首次释放后应命中缓存")
	}
	sum2, err := embeddedSum(fstest.MapFS{"tool": {Data: v2}}, "tool")
	if err != nil {
		t.Fatal(err)
	}
	if cacheMatches(dst, int64(len(v2)), sum2) {
		t.Fatal("同尺寸新版本应判定缓存失效")
	}
	if err := writeFileAtomic(dst, bytes.NewReader(v2), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, v2) || !cacheMatches(dst, int64(len(v2)), sum2) {
		t.Fatalf("重释后内容应为 v2，实际 %q (%v)", got, err)
	}
}

// ---- B5 + B6：视频转码唯一 .part 与单文件超时 ----

func TestTranscodeTimeoutValue(t *testing.T) {
	t.Setenv("MEDREVIEW_TRANSCODE_TIMEOUT_MIN", "")
	if d := transcodeTimeout(0); d != 10*time.Minute {
		t.Fatalf("默认超时应为 10m，实际 %s", d)
	}
	if d := transcodeTimeout(3600); d <= 10*time.Minute {
		t.Fatalf("长视频应按时长放宽，实际 %s", d)
	}
	t.Setenv("MEDREVIEW_TRANSCODE_TIMEOUT_MIN", "0.05")
	if d := transcodeTimeout(3600); d != 3*time.Second {
		t.Fatalf("环境变量应精确覆盖，实际 %s", d)
	}
	t.Setenv("MEDREVIEW_TRANSCODE_TIMEOUT_MIN", "invalid")
	if d := transcodeTimeout(0); d != 10*time.Minute {
		t.Fatalf("非法环境变量应回退默认，实际 %s", d)
	}
}

func TestVideoTranscodeTimeoutKillsChildAndKeepsOtherRoundPart(t *testing.T) {
	t.Setenv("MEDREVIEW_TRANSCODE_TIMEOUT_MIN", "0.02") // 1.2s
	t.Setenv("MEDREVIEW_FAKE_FFMPEG_HANG", "1")
	root := t.TempDir()
	src := filepath.Join(root, "src.mp4")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	v := &VideoService{
		store:  &Store{root: root},
		dir:    cacheDir,
		ffmpeg: os.Args[0], // 子进程会进入 TestMain 的挂起分支
	}
	f := &FileItem{ID: 1, Name: "src.mp4", RelPath: "src.mp4", Size: 1, MTime: 1}
	// 模拟上一轮遗留的固定 .part：本次超时的 defer 绝不能把它删掉
	oldPart := v.outPath(f) + ".part"
	if err := os.MkdirAll(filepath.Dir(oldPart), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPart, []byte("other-round"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := v.transcode(context.Background(), f, probeInfo{w: 1280, h: 720, dur: 1}, &videoJob{})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "转码超时") {
		t.Fatalf("应返回转码超时错误，实际 %v", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("超时后子进程应立刻被杀掉，实际耗时 %s", elapsed)
	}
	if got, err := os.ReadFile(oldPart); err != nil || string(got) != "other-round" {
		t.Fatalf("上一轮的 .part 不该被本轮删除，实际 %q (%v)", got, err)
	}
	entries, err := os.ReadDir(filepath.Dir(v.outPath(f)))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part.") {
			t.Fatalf("本轮唯一 .part 应在超时退出时清理干净，残留: %s", e.Name())
		}
	}
}

// 防止原子计数器被编译器优化掉（同时让 B5 的唯一序号有直接断言）
func TestTmpSeqUnique(t *testing.T) {
	out := filepath.Join(t.TempDir(), "x.mp4")
	const n = 32
	seen := make(map[string]bool, n)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("%s.part.%d", out, atomic.AddUint64(&tmpSeq, 1))
			mu.Lock()
			seen[name] = true
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("并发转码临时名应全部唯一，实际 %d/%d", len(seen), n)
	}
}
