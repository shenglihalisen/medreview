package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// 内嵌 AI 资源（模型 + 当前平台的 ONNX Runtime 动态库）。
//
// 2026-11-14：改用纯 Go ONNX 绑定后，不再需要单独的 qcai.exe；主程序把自己
// 以 -qcai-worker 再启动一次即可。这里只负责把「模型」和「本平台的动态库」
// 释放到本地缓存，让 worker 能按路径加载。
//
// 释放策略与 ffmpeg 一致：目标 %LocalAppData%（Windows）/ ~/.cache（Unix）下的
// medreview/tools/qcml2/，按大小 + SHA256 双重校验复用，唯一 .part + rename 原子落盘。
// 模型全平台共用一份，动态库由 ai_embed_lib_*.go 按 GOOS/GOARCH 提供。

//go:embed tools/qcml/qc_quality.onnx
var aiModelFS embed.FS

const aiModelEmbedPath = "tools/qcml/qc_quality.onnx"

var (
	aiOnce            sync.Once
	aiModelPathCached string
	aiLibPathCached   string
	replaceMu         sync.Mutex
)

// embeddedAIFiles 返回 (模型路径, 动态库路径)。任一为空表示 AI 不可用，
// 调用方（QCManager）据此降级，其余 QC 不受影响。
func embeddedAIFiles() (string, string) {
	aiOnce.Do(func() {
		libName, libData := aiLibAsset()
		if libName == "" || len(libData) == 0 {
			log.Printf("AI: 当前平台没有内嵌的 ONNX Runtime 库，AI 检测不可用")
			return
		}
		modelData, err := aiModelFS.ReadFile(aiModelEmbedPath)
		if err != nil {
			log.Printf("AI: 读取内嵌模型失败（%v），AI 检测不可用", err)
			return
		}
		base, err := os.UserCacheDir()
		if err != nil {
			log.Printf("AI: 取缓存目录失败（%v），AI 检测不可用", err)
			return
		}
		dir := filepath.Join(base, "medreview", "tools", "qcml2")
		files := []struct {
			name string
			data []byte
		}{
			{"qc_quality.onnx", modelData},
			{libName, libData},
		}
		need, total := false, int64(0)
		for _, f := range files {
			total += int64(len(f.data))
			sum := sha256.Sum256(f.data)
			if !cacheMatches(filepath.Join(dir, f.name), int64(len(f.data)), sum[:]) {
				need = true
			}
		}
		if need {
			log.Printf("首次运行：释放 AI 资源（共 %d MB）到 %s", total>>20, dir)
			if err := aiWriteAll(dir, files); err != nil {
				log.Printf("AI: 释放失败（%v），AI 检测不可用", err)
				return
			}
		}
		aiModelPathCached = filepath.Join(dir, "qc_quality.onnx")
		aiLibPathCached = filepath.Join(dir, libName)
	})
	return aiModelPathCached, aiLibPathCached
}

func aiWriteAll(dir string, files []struct {
	name string
	data []byte
}) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range files {
		dst := filepath.Join(dir, f.name)
		if err := writeFileAtomic(dst, bytes.NewReader(f.data), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// ---- 跨平台内嵌工具释放公共部分（ai / ffmpeg / magick / copy 共用） ----

// embeddedSum 流式计算 embed.FS 中某个文件的 SHA256；不把整个 exe 读进内存。
func embeddedSum(fsys fs.FS, name string) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// cacheMatches 检查缓存文件是否与内嵌内容一致：大小 + SHA256 双重校验。
// 只比大小会让"同尺寸但内容不同"的旧缓存（例如被截断/替换/版本迭代）蒙混过关。
func cacheMatches(path string, size int64, sum []byte) bool {
	if len(sum) != sha256.Size {
		return false
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return bytes.Equal(h.Sum(nil), sum)
}

// writeFileAtomic 用 os.CreateTemp 生成同目录全局唯一临时文件写入 r，
// 再原子替换 dst。perm 在关闭前设置，保证 Unix 上 rename 后立刻可执行。
func writeFileAtomic(dst string, r io.Reader, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".part.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := replaceFileAtomic(tmp, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// replaceFileAtomic 把 tmp 就位到 dst。
//   - Unix：os.Rename 本身就能原子覆盖已存在的 dst；
//   - Windows：rename 不能覆盖已存在文件。绝不先 os.Remove(dst) 再 rename
//     （Remove 成功而 rename 失败会把旧文件弄丢），而是先把旧文件改名到同目录
//     唯一备份名，再 rename tmp -> dst；任一步失败都把旧文件还原/留在备份处。
func replaceFileAtomic(tmp, dst string) error {
	// Windows 的「备份旧文件 -> rename 新文件 -> 删备份」三步不是原子的，
	// 并发写同一 dst 时多个 goroutine 会互相抢备份并导致还原失败；
	// 用进程级锁串行化这段极短的交接（实际 IO 都在锁外完成）。
	replaceMu.Lock()
	defer replaceMu.Unlock()
	if _, err := os.Lstat(dst); err != nil {
		if os.IsNotExist(err) {
			return os.Rename(tmp, dst)
		}
		return fmt.Errorf("检查目标 %s: %w", dst, err)
	}
	if runtime.GOOS != "windows" {
		return os.Rename(tmp, dst)
	}
	backup, err := reserveUniquePath(filepath.Dir(dst), filepath.Base(dst)+".old.*")
	if err != nil {
		return fmt.Errorf("生成备份名: %w", err)
	}
	if err := os.Rename(dst, backup); err != nil {
		return fmt.Errorf("备份旧文件 %s: %w", dst, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		if rbErr := os.Rename(backup, dst); rbErr != nil {
			return fmt.Errorf("就位 %s: %v；还原旧文件 %s 失败（备份仍在）: %w", dst, err, backup, rbErr)
		}
		return fmt.Errorf("就位 %s: %w（旧文件已还原）", dst, err)
	}
	_ = os.Remove(backup)
	return nil
}

// reserveUniquePath 在同目录占一个不存在的唯一名字（随即释放），供 rename 备份使用。
func reserveUniquePath(dir, pattern string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return name, nil
}
