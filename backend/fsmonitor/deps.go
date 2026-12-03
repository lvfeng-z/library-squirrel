package fsmonitor

import (
	"context"
	"path/filepath"
	"runtime"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/staging"
	"github.com/library-squirrel/backend/util/fingerprint"
)

// OfflineChangeProvider 离线变更追溯(基于持久日志)。
// 提供能力：基于操作系统持久变更日志追溯应用未运行期间发生的精确变更，
// 区别于全量对账(对账只发现"当前状态不一致"，无法区分"本次离线变的"还是"历史遗留")。
// 平台实现：Windows(USN Journal，NTFS 卷级持久变更日志)可实现；
//
//	Linux/macOS 无原生等价 → 不注入，退化为全量对账。
//
// 首版接口预留，暂不实现。
type OfflineChangeProvider interface {
	// ChangesSince 从给定游标续读变更，返回离线期间变更列表与新游标。
	// cursor 为 nil 时由实现决定起点。游标跨重启持久化由上层负责。
	ChangesSince(ctx context.Context, cursor OfflineCursor) (changes []FileChange, next OfflineCursor, err error)
}

// ReconciliationScanner 全量对账：比对工作目录实际文件与 persistent_store 记录，产出差异集。
// 首版离线主实现(三平台统一)。
type ReconciliationScanner interface {
	Scan(ctx context.Context) (DiffSet, error)
}

// Deps 工作目录监控所需依赖集合，各能力以指针持有，nil 表示该能力降级不可用。
type Deps struct {
	LiveSource             LiveEventSource        // 实时事件流，环境不可用时为 nil
	OfflineProvider        OfflineChangeProvider  // 离线追溯，仅 Windows 可用，nil = 全量对账
	Scanner                ReconciliationScanner  // 全量对账，通用(离线对账实现就位后填充)
	Fingerprinter          fingerprint.Computer   // 内容指纹，通用
	StoreReader            StoreReader            // persistent_store 读取(按指纹/路径查记录)，store 域关联层依赖
	StoreRepairer          StoreRepairer          // persistent_store 修复(改 file_path/置失效)，store 域修复层依赖
	BackupReader           BackupReader           // backup 清单行读取(按路径/前缀/全量)，nil = backup 域整体降级
	BackupRepairer         BackupRepairer         // backup 清单行移动同步(改路径)，nil = backup 移动修复不可用
	BackupFileRestorer     BackupFileRestorer     // backup 清单行文件复原(经备份模块)，nil = backup 复原降级报错
	BackupMissingConfirmer BackupMissingConfirmer // backup 缺失确认(治理模块事务链实现)，nil = backup 缺失确认不可用
}

// NewPlatformDeps 按当前操作系统构造可用依赖集合，不可用能力留 nil 并记录降级日志。
// usnEnabled 控制是否启用 USN 离线精确追溯（仅 Windows 且需管理员；开关开但非管理员则降级对账）。
// cursorStore 为 USN provider 的游标持久化依赖（仅 Windows USN 用，非 Windows 忽略）。
func NewPlatformDeps(workDir string, usnEnabled bool, cursorStore CursorStore) *Deps {
	d := &Deps{
		Fingerprinter: fingerprint.NewHeadComputer(),
	}
	// 暂存总根整体免挂 watch：其内作用域创建走「临时目录→rename 定名」，动态补 watch 的
	// 打开窗口与该 rename 竞态会令其随机撞 sharing violation；且暂存事件不入任何处理域
	if src, err := NewFsnotifySource(workDir, filepath.Join(workDir, staging.RootName)); err == nil {
		d.LiveSource = src
	} else {
		logger.Log.Warnf("[fsmonitor] 实时事件源不可用，运行时监控降级为仅启动对账: %v", err)
	}
	switch runtime.GOOS {
	case "windows":
		// USN 离线精确追溯门控（D8）：开关开启 + 管理员权限 才注入 provider
		if usnEnabled {
			if isElevated() {
				d.OfflineProvider = NewUsnProvider(workDir, cursorStore)
				logger.Log.Infof("[fsmonitor] USN 离线精确追溯已启用（管理员权限）")
			} else {
				logger.Log.Warnf("[fsmonitor] USN 离线追溯开关已开启，但当前非管理员运行，降级为全量对账（USN 卷级读取需管理员权限）")
			}
		}
	}
	return d
}
