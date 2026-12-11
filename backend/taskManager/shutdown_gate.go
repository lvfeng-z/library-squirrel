package taskManager

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/library-squirrel/backend/base/logger"
)

// ShutdownGate 程序退出前的阻断点统一封装：模块把「退出前必须完成的自持收尾」注册为阻断项，
// app 在窗口销毁后、进程退出前调用 WaitAll 有界等待全部完成。任务模块是首个注册方（优雅关闭：
// 暂停全部瞬态任务、等待稳态并终刷落盘）；其他模块将来需要阻断程序关闭时走同一注册，不各自
// 在窗口事件或退出序列里另写等待。
type ShutdownGate struct {
	mu       sync.Mutex
	blockers []shutdownBlocker
}

// shutdownBlocker 单个退出阻断项：name 供日志定位；wait 须自持有界（尊重传入 ctx 的取消），
// 完成返回 nil，超时/失败返回错误由 WaitAll 汇总上报。budget>0 时 WaitAll 为该项单独派生带
// 该上限的上下文（前一项耗尽自己的预算不挤占后一项——各项预算互不共享）；budget<=0 的项
// 沿用 WaitAll 调用方的原始上下文（原行为，向后兼容）
type shutdownBlocker struct {
	name   string
	wait   func(ctx context.Context) error
	budget time.Duration
}

// NewShutdownGate 创建退出阻断点（无注册项时 WaitAll 直通返回）
func NewShutdownGate() *ShutdownGate {
	return &ShutdownGate{}
}

// Register 注册一个不带预算上限的退出阻断项（按注册顺序等待；同名重复注册各自独立执行）：
// 等待沿用 WaitAll 调用方的原始上下文，整体时限由调用方控制（原行为）
func (g *ShutdownGate) Register(name string, wait func(ctx context.Context) error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blockers = append(g.blockers, shutdownBlocker{name: name, wait: wait})
}

// RegisterWithBudget 注册一个带预算上限的退出阻断项（按注册顺序等待；同名重复注册各自独立
// 执行）：WaitAll 等待该项时单独派生带该上限的上下文——前一项耗尽自己的预算后，本项仍按
// 自己的预算起算，不被挤占。调用方的总预算应取各项之和（预算项之和加无预算项的等待需要）。
// 预算不改变「单项错误记录后继续其余项」的汇总语义
func (g *ShutdownGate) RegisterWithBudget(name string, budget time.Duration, wait func(ctx context.Context) error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blockers = append(g.blockers, shutdownBlocker{name: name, wait: wait, budget: budget})
}

// WaitAll 顺序等待全部阻断项完成。单项错误记录后继续其余项（退出收尾互不依赖，一项失败
// 不掩盖其余项的完成情况），返回聚合错误；带预算的项在调用方 ctx 之上叠加自己的上限（先
// 到期者生效），不带预算的项直接受调用方 ctx 控制——整体有界由调用方经 ctx 控制
func (g *ShutdownGate) WaitAll(ctx context.Context) error {
	g.mu.Lock()
	blockers := append([]shutdownBlocker(nil), g.blockers...)
	g.mu.Unlock()

	var errs []error
	for _, b := range blockers {
		waitCtx := ctx
		cancel := func() {}
		if b.budget > 0 {
			waitCtx, cancel = context.WithTimeout(ctx, b.budget)
		}
		err := b.wait(waitCtx)
		cancel()
		if err != nil {
			logger.Log.Warnf("[ShutdownGate] 退出阻断项 %s 未正常完成: %v", b.name, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
