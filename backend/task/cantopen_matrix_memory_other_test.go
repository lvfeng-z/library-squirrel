//go:build !windows

package task

// 非 Windows 平台无私有内存采样实现：TEMP 形态矩阵在该平台整体跳过（拒写形态依赖
// icacls），采样句柄恒 nil，矩阵结果的内存字段按不支持处理。

func startMatrixMemorySampler() matrixMemorySampler { return nil }
