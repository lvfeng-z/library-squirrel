// Package tempdir 承载进程 TEMP 目录的启动期探测与结果快照。
// SQLite 的临时文件落点取自进程 TEMP/TMP 环境变量解析出的目录，目录存在但不可写
// （ACL 拒写等形态）时，大批量语句执行中的临时文件创建才会失败——启动期试建、
// 试删一个临时文件把这一环境形态提前暴露，快照供运行期错误记录关联定位。
package tempdir

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Snapshot 一次 TEMP 目录探测的结果快照
type Snapshot struct {
	Dir      string    // 进程 TEMP 目录（与 SQLite 临时文件落点同源）
	Writable bool      // true=可创建、关闭并删除临时文件
	Detail   string    // 探测结果说明（失败时含原因）
	At       time.Time // 探测时刻
}

var (
	mu       sync.RWMutex
	snapshot Snapshot
	probed   bool
)

// Probe 对进程 TEMP 目录做可写探测：试建、关闭、删除一个临时文件。结果存入快照
// 供运行期关联。探测失败只反映环境状态，不改变调用方流程。
func Probe() Snapshot {
	dir := os.TempDir()
	snap := Snapshot{Dir: dir, At: time.Now()}
	f, err := os.CreateTemp(dir, "sqlite-temp-probe-*")
	if err != nil {
		snap.Detail = fmt.Sprintf("试建临时文件失败: %v", err)
		store(snap)
		return snap
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		snap.Detail = fmt.Sprintf("临时文件 %s 关闭失败: %v", name, err)
		os.Remove(name)
		store(snap)
		return snap
	}
	if err := os.Remove(name); err != nil {
		snap.Detail = fmt.Sprintf("临时文件 %s 删除失败: %v", name, err)
		store(snap)
		return snap
	}
	snap.Writable = true
	snap.Detail = "试建、关闭、删除临时文件成功"
	store(snap)
	return snap
}

// Current 返回最近一次探测结果；启动期未探测时返回未探测快照
func Current() Snapshot {
	mu.RLock()
	defer mu.RUnlock()
	if !probed {
		return Snapshot{Detail: "启动期未探测"}
	}
	return snapshot
}

// store 落盘最近一次探测结果（只增不改语义：后次探测覆盖前次）
func store(snap Snapshot) {
	mu.Lock()
	defer mu.Unlock()
	snapshot = snap
	probed = true
}
