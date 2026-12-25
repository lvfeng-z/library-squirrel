package main

// 库根（workdir）跨进程独占锁（联合治理方案阶段2 裁决A）：库文件独占锁（dbownerlock.go）
// 只保护数据目录，不同数据目录实例指向同一库根时资源文件竞争无保护。本锁以库根内固定名
// 伴随文件承载排他字节范围锁（复用库独占锁的成熟模式与 lockFileExclusive 原语），锁随句柄
// 关闭与进程退出自动释放，崩溃无残留。锁文件固定于库根根目录——同一目录的不同路径书写
// 形态天然收敛到同一物理文件；文件位于 store/backup 扫描白名单之外（workdirGuard 探针
// 文件同一形态），创建发生在监控启动前且运行期不移除，不产生监控事件。运行期改库根经
// 设置保存回调换挂（app.go SetAfterSave 注入处）。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
)

// workDirLockFileName 库根独占锁的伴随文件名（库根根目录下固定名）
const workDirLockFileName = ".library-squirrel.ownerlock"

// errWorkDirOwnedByAnotherInstance 库根已被其他应用实例持有（独占锁未取得）。
// 文案用户可读：说明同库根已有另一实例在运行
var errWorkDirOwnedByAnotherInstance = errors.New("资源库目录已被另一个应用实例占用（同库根独占锁未取得）：请勿在多个程序实例中打开同一资源库目录")

// workDirOwnerLock 已取得的库根独占锁：持锁句柄存活至进程退出或运行期换根释放
type workDirOwnerLock struct {
	file    *os.File
	workDir string // 取锁时的库根书写形态（换根判定经规范化键比较）
}

// release 释放库根独占锁（幂等；生产路径仅运行期换根调用，测试用）
func (l *workDirOwnerLock) release() {
	if l == nil || l.file == nil {
		return
	}
	_ = l.file.Close()
	l.file = nil
}

// AcquireWorkDirOwnerLock 取得库根的进程级独占锁。锁未取得（他实例在先）返回
// errWorkDirOwnedByAnotherInstance；锁文件创建/加锁的其他失败按启动错误返回。
// 库根目录不存在时先创建（库根属应用管理的资源存储根，首次写盘亦会创建）
func AcquireWorkDirOwnerLock(workDir string) (*workDirOwnerLock, error) {
	if workDir == "" {
		return nil, errors.New("库根为空，无法取得库根独占锁")
	}
	lockPath := filepath.Join(workDir, workDirLockFileName)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建资源库目录失败: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, fmt.Errorf("创建库根独占锁文件失败: %w", err)
	}
	if err := lockFileExclusive(f); err != nil {
		_ = f.Close()
		if errors.Is(err, errLockHeldByOtherProcess) {
			return nil, errWorkDirOwnedByAnotherInstance
		}
		return nil, fmt.Errorf("库根独占锁加锁失败: %w", err)
	}
	logger.Log.Infof("已取得库根独占锁: %s", lockPath)
	return &workDirOwnerLock{file: f, workDir: workDir}, nil
}

// sameWorkDirPath 判定两个库根书写形态是否同指：分隔符统一、去尾斜杠、Windows 大小写
// 折叠——复用备份规范化键口径（NormalizeBackupWorkdirKey），不引入第二套路径比较语义。
// 空串等同未配置，两侧一致即同指
func sameWorkDirPath(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	return entity.NormalizeBackupWorkdirKey(a) == entity.NormalizeBackupWorkdirKey(b)
}
