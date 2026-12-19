// Package winfs Windows 文件系统平台细节封装（领域无关纯能力包，输入输出为基础类型路径）。
// 当前承载：带瞬态重试的原子改名与 errno 分类——「新建即改名」场景下，进程外扫描类句柄
// （杀软实时防护/搜索索引器）会在新文件关闭后的毫秒级窗口内短暂持有路径，令 rename 被
// 内核拒绝（ERROR_SHARING_VIOLATION / ERROR_ACCESS_DENIED，见 backup/placement_windows.go
// 同机理前科）。此类占用为可自愈瞬态，有界重试可消除；真权限拒绝与其余 errno 不可自愈，
// 原样有界失败且分类保留（IsTransientRenameErr 可辨）。
package winfs

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrTransientExhausted 瞬态占用类改名重试预算耗尽（有界失败哨兵）：与单次不可重试失败
// 可经 errors.Is 区分；底层 errno 分类保留在 %w 包装链内（IsTransientRenameErr 仍可辨
// 「占用类瞬态」与「真权限拒绝等其余失败」）。
var ErrTransientExhausted = errors.New("rename 瞬态占用重试耗尽")

// defaultTransientBackoff 默认退避序列：3 次重试 250/500/1000ms（总增时延 ≤1.75s，仅落在
// 本来就要失败的任务上；发生率 <0.01% 任务，对批量吞吐影响可忽略）。
var defaultTransientBackoff = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 1000 * time.Millisecond}

// RenameOptions 改名选项。
type RenameOptions struct {
	// NoReplace 目标已存在时内核级拒绝移动（不覆盖既有目标，无「检查后移动」竞态窗口）。
	// 作用域定名类「目标不该存在」的改名必须置位；提交点落位类保持 os.Rename 既有覆盖语义
	// 时留零值。仅 Windows 生效；非 Windows 直通 os.Rename（该修复面为 Windows 句柄占用
	// 瞬态特有）。
	NoReplace bool
	// Backoff 瞬态重试退避序列（nil 用 defaultTransientBackoff）。测试注入短退避用。
	Backoff []time.Duration
}

// RenameAtomic 带瞬态重试的原子改名：首试与 os.Rename 同步执行（不因 ctx 已取消而跳过，
// 与修复前行为一致）；失败且属瞬态占用类（IsTransientRenameErr）时按 Backoff 退避重试，
// 最多 3 次（1 次初始 + 3 次重试），每拍退避等待经 ctx 取消立即让位（不傻等，返回
// context.Canceled 包装错误）。目标已存在（IsTargetExistsErr，NoReplace 时内核拒绝覆盖）
// 与其余不可重试错误立即原样返回，绝不重试——重试不得把目标冲突误判为瞬态。
// 预算耗尽返回 ErrTransientExhausted 包装错误（携 attempts 与最终 errno 分类）。
func RenameAtomic(ctx context.Context, oldPath, newPath string, opts RenameOptions) error {
	return renameWithRetry(ctx, oldPath, newPath, opts, renameOnce, waitFor)
}

// renameWithRetry 重试编排（renameOnce/waitFor 为参数以便测试注入故障序列与退避）。
func renameWithRetry(ctx context.Context, oldPath, newPath string, opts RenameOptions,
	attempt func(noReplace bool, oldPath, newPath string) error,
	wait func(ctx context.Context, d time.Duration) error) error {
	backoff := opts.Backoff
	if backoff == nil {
		backoff = defaultTransientBackoff
	}
	for attempts := 1; ; attempts++ {
		err := attempt(opts.NoReplace, oldPath, newPath)
		if err == nil {
			return nil
		}
		if !IsTransientRenameErr(err) {
			// 目标已存在（NoReplace 内核拒绝覆盖）或真权限拒绝等其余 errno：有界失败不重试，
			// 错误原样上抛保分类语义
			return err
		}
		if attempts > len(backoff) {
			return fmt.Errorf("%w(attempts=%d): %w", ErrTransientExhausted, attempts, err)
		}
		// 退避一拍：ctx 取消立即让位（重试等待不傻等，可中断段不被变相拉长）
		if werr := wait(ctx, backoff[attempts-1]); werr != nil {
			return werr
		}
	}
}

// waitFor 等待一拍退避：ctx 取消立即让位返回 context.Canceled 包装错误，正常到点返回 nil。
func waitFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("rename 重试等待让位于取消: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// renameOnce 单次改名尝试由平台文件提供：rename_windows.go（NoReplace 走 MoveFileEx 不带
// REPLACE_EXISTING，否则 os.Rename 保持覆盖语义）与 rename_other.go（非 Windows 直通）。

// IsTransientRenameErr / IsTargetExistsErr errno 分类由平台文件提供，定义见
// rename_windows.go / rename_other.go。
