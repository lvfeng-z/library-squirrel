package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ErrPluginOperationInProgress 同一插件的改动操作撞车：已有另一操作进行中，本次立即被拒
var ErrPluginOperationInProgress = errors.New("plugin operation in progress")

// 操作占位名：登记进占位表的操作原话，取「插件」页按钮与入口的界面用语（撞车拒绝文案与
// 页面悬停说明以此措辞告知用户）
const (
	opNameInstall    = "安装"
	opNameUpgrade    = "升级"
	opNameRepair     = "修复"
	opNameUninstall  = "卸载"
	opNameSetTrusted = "设置信任"
	opNameUntrust    = "取消信任"
	opNameDecline    = "跳过此构建"
	opNameRestore    = "重新提示"
	opNameRun        = "运行"
)

// opLockTable 操作占位表：按插件公开 ID 记录「进行中的操作名」，是同一插件改动操作的唯一
// 互斥点。acquire 拿到或被拒、不排队不等待（拒绝不产生长时间挂起的请求）；release 由持有方
// 以 defer 调用（操作中途 panic 也释放）。表清空时经关闭的空闲信号唤醒 waitIdle 等待方
type opLockTable struct {
	mu sync.Mutex
	// inFlight 插件公开 ID → 进行中的操作名
	inFlight map[string]string
	// idleCh 空表信号：表清空时关闭、空表取首个占位时重建，waitIdle 据此等待
	idleCh chan struct{}
}

// newOpLockTable 创建操作占位表（初始空表即空闲）
func newOpLockTable() *opLockTable {
	ch := make(chan struct{})
	close(ch)
	return &opLockTable{
		inFlight: make(map[string]string),
		idleCh:   ch,
	}
}

// acquire 登记操作占位：该插件已有操作进行中则立即返回拒绝（错误可用 errors.Is 判定
// ErrPluginOperationInProgress，文案携带进行中的操作名），否则登记本次操作
func (t *opLockTable) acquire(publicId, opName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if current, held := t.inFlight[publicId]; held {
		return fmt.Errorf("%w: 该插件正在%s，请等%s完成后再试", ErrPluginOperationInProgress, current, current)
	}
	if len(t.inFlight) == 0 {
		t.idleCh = make(chan struct{})
	}
	t.inFlight[publicId] = opName
	return nil
}

// release 清除操作占位：与登记同名才清除（防串名误清其它操作的占位）。表因此清空时关闭
// 空闲信号唤醒等待方
func (t *opLockTable) release(publicId, opName string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inFlight[publicId] != opName {
		return
	}
	delete(t.inFlight, publicId)
	if len(t.inFlight) == 0 {
		close(t.idleCh)
	}
}

// waitIdle 等操作占位表清空（供关窗等待使用）：表已空立即返回成功；等待期间上下文结束时
// 返回错误并携带仍在进行的操作名（表恰在其间清空则按空闲返回成功）
func (t *opLockTable) waitIdle(ctx context.Context) error {
	t.mu.Lock()
	if len(t.inFlight) == 0 {
		t.mu.Unlock()
		return nil
	}
	idle := t.idleCh
	t.mu.Unlock()

	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		// 双检：上下文结束与表清空并发时以表态为准
		t.mu.Lock()
		ops := t.operationsLocked()
		empty := len(ops) == 0
		t.mu.Unlock()
		if empty {
			return nil
		}
		return fmt.Errorf("等待插件操作完成超时，仍在进行：%s（%w）", strings.Join(ops, "、"), ctx.Err())
	}
}

// operationsLocked 快照进行中的操作名列表（调用方须持 mu）
func (t *opLockTable) operationsLocked() []string {
	ops := make([]string, 0, len(t.inFlight))
	for _, op := range t.inFlight {
		ops = append(ops, op)
	}
	return ops
}
