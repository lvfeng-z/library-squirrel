//go:build windows

package task

// 子进程私有内存（Windows Private Bytes 口径）峰值采样：经 psapi GetProcessMemoryInfo
// 周期读自身 PROCESS_MEMORY_COUNTERS_EX.PrivateUsage。负载期间短时峰由 2ms 周期采样
// 近似——两次样本间的尖峰可能被低估，测试输出已注明口径。

import (
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetProcessMemoryInfo = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

// processMemoryCountersEx Win32 PROCESS_MEMORY_COUNTERS_EX 镜像：PrivateUsage=进程
// 私有提交内存（任务管理器「提交大小」同口径）
type processMemoryCountersEx struct {
	CB                      uint32
	PageFaultCount          uint32
	PeakWorkingSetSize      uintptr
	WorkingSetSize          uintptr
	QuotaPeakPagedPoolUsage uintptr
	QuotaPagedPoolUsage     uintptr
	QuotaNonPagedPoolUsage  uintptr
	PagefileUsage           uintptr
	PeakPagefileUsage       uintptr
	PrivateUsage            uintptr
}

// windowsPrivateMemorySampler 自身进程私有内存周期采样器
type windowsPrivateMemorySampler struct {
	mu   sync.Mutex
	peak uint64
	stop chan struct{}
	done chan struct{}
}

// startMatrixMemorySampler 启动周期采样并记录首个样本；返回 nil 表示采样不可用
// （矩阵结果的内存字段按不支持处理）
func startMatrixMemorySampler() matrixMemorySampler {
	s := &windowsPrivateMemorySampler{stop: make(chan struct{}), done: make(chan struct{})}
	if !s.sample() {
		return nil
	}
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				s.sample() // 停止前补采一次，吸收两次 tick 之间的短时峰
				return
			case <-ticker.C:
				s.sample()
			}
		}
	}()
	return s
}

// sample 读一次私有内存并推进峰值；读取失败返回 false
func (s *windowsPrivateMemorySampler) sample() bool {
	var counters processMemoryCountersEx
	counters.CB = uint32(unsafe.Sizeof(counters))
	r1, _, _ := procGetProcessMemoryInfo.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&counters)), unsafe.Sizeof(counters))
	if r1 == 0 {
		return false
	}
	v := uint64(counters.PrivateUsage)
	s.mu.Lock()
	if v > s.peak {
		s.peak = v
	}
	s.mu.Unlock()
	return true
}

// current 读当前私有内存；读取失败返回 0
func (s *windowsPrivateMemorySampler) current() uint64 {
	var counters processMemoryCountersEx
	counters.CB = uint32(unsafe.Sizeof(counters))
	r1, _, _ := procGetProcessMemoryInfo.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&counters)), unsafe.Sizeof(counters))
	if r1 == 0 {
		return 0
	}
	return uint64(counters.PrivateUsage)
}

// stopAndPeak 停止采样并返回过程峰值（阻塞至采样循环退出）
func (s *windowsPrivateMemorySampler) stopAndPeak() uint64 {
	close(s.stop)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}
