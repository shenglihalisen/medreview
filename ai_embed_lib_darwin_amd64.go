//go:build darwin && amd64

package main

import _ "embed"

// 本平台内嵌的 ONNX Runtime 动态库（ORT 1.23.x，API 23，MIT；绑定库 onnxruntime_purego v1.28.0 刻意按 API 23 调用，勿单独升级任一方）。
//go:embed tools/onnxruntime/darwin-amd64/libonnxruntime.dylib
var aiLibEmbed []byte

// aiLibAsset 返回释放到缓存目录时使用的文件名与内容。
func aiLibAsset() (string, []byte) {
	return "libonnxruntime.dylib", aiLibEmbed
}
