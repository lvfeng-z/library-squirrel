package main

// 同库跨进程独占锁：应用进程在初始化数据库前，按规范化后的数据库文件路径取得一把
// 进程级排他文件锁（锁随进程消亡，崩溃无残留）。取得独占后才允许开放任务服务与未完成
// 树的启动接管——两个应用实例指向同一数据目录时，后到者拿不到锁即退出，不初始化任务
// 服务、不接管在途任务。锁以独立的伴随文件承载（字节范围锁按文件对象生效，同库的不同
// 路径书写形态经规范化收敛到同一把锁），与 SQLite 自身对库文件的字节锁互不干扰。

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/library-squirrel/backend/base/logger"
)

// errDataDirOwnedByAnotherInstance 同数据目录的数据库已被其他应用实例持有（独占锁未取得）
var errDataDirOwnedByAnotherInstance = errors.New("同数据目录已有应用实例在运行（数据库独占锁未取得）")

// dbOwnerLock 已取得的库独占锁：持锁文件句柄存活至进程退出，句柄关闭即释放
type dbOwnerLock struct {
	file *os.File
}

// release 释放独占锁（幂等；生产路径进程生命周期内不调用，测试用）
func (l *dbOwnerLock) release() {
	if l == nil || l.file == nil {
		return
	}
	_ = l.file.Close()
	l.file = nil
}

// AcquireDbOwnerLock 取得数据库文件的进程级独占锁。锁未取得（他实例在先）返回
// errDataDirOwnedByAnotherInstance；锁文件创建/加锁的其他失败按启动错误返回。
func AcquireDbOwnerLock(dbPath string) (*dbOwnerLock, error) {
	lockPath, err := resolveDbLockPath(dbPath)
	if err != nil {
		return nil, err
	}
	// 锁文件与库同目录：库目录尚未存在（首次启动）时先建，database 目录属用户数据目录的标准子目录
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, err
	}
	if err := lockFileExclusive(f); err != nil {
		_ = f.Close()
		if errors.Is(err, errLockHeldByOtherProcess) {
			return nil, errDataDirOwnedByAnotherInstance
		}
		return nil, err
	}
	logger.Log.Infof("已取得数据库独占锁: %s", lockPath)
	return &dbOwnerLock{file: f}, nil
}

// resolveDbLockPath 由数据库路径派生锁文件路径：目录经符号链接解析（目录先于库文件存在，
// 首次启动亦可解析）、路径清洗与 Windows 大小写折叠后，不同书写形态的同一数据目录收敛
// 到同一路径；锁文件名 = 库文件名 + ".ownerlock"
func resolveDbLockPath(dbPath string) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", err
	}
	dir, file := filepath.Split(filepath.Clean(abs))
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	normalized := filepath.Join(dir, file)
	if runtime.GOOS == "windows" {
		normalized = strings.ToLower(normalized)
	}
	return normalized + ".ownerlock", nil
}
