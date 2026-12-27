//go:build linux || darwin

package main

// 内嵌工具释放器（Linux / macOS 共用）：把 embed.FS 里的工具写到用户缓存目录，
// 返回目录路径；失败返回空串，findTool 会继续走 PATH 兜底。
//
// 与 Windows 版同策略：按大小 + SHA256 双重校验（同尺寸内容变化也能识别并自动重释）；
// 用 os.CreateTemp 唯一临时文件再 rename，避免并发实例互相踩到半截文件。
// Unix 平台额外一步：内嵌文件没有执行位，释放与缓存命中时都要确保 0755。

import (
	"embed"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
)

// extractEmbedded 把 srcDir 下的所有文件释放到用户缓存目录。
func extractEmbedded(fsys embed.FS, srcDir string) string {
	cache, err := os.UserCacheDir()
	if err != nil || cache == "" {
		return ""
	}
	dst := filepath.Join(cache, "medreview", filepath.Base(srcDir))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return ""
	}
	entries, err := fs.ReadDir(fsys, srcDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		src, err := fsys.Open(path.Join(srcDir, name))
		if err != nil {
			continue
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			continue
		}
		target := filepath.Join(dst, name)
		sum, err := embeddedSum(fsys, path.Join(srcDir, name))
		if err == nil && cacheMatches(target, info.Size(), sum) {
			src.Close()
			// 缓存命中同样要保证执行位（历史缓存或外部拷贝可能丢了 0755）
			if err := os.Chmod(target, 0o755); err != nil {
				log.Printf("内嵌工具 %s 补执行位失败: %v", target, err)
			}
			continue
		}
		werr := writeFileAtomic(target, src, 0o755)
		src.Close()
		if werr != nil {
			log.Printf("释放内嵌工具 %s 失败: %v", target, werr)
		}
	}
	return dst
}
