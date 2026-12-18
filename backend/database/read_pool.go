// 连接池读写分流候选（方案阶段3实验二/三）：LIBSQ_POOL_RW=1 门控启用「单写连接 +
// 有限独立只读连接」。写池承载全部写入与事务（SetMaxOpenConns(1) 不变）；只读池
// 仅承接分配清单内具备明确独立读语义的调用（见
// ai/tools/testing/runs/20261217-大批量任务执行吞吐/stage3-pool/design.md）。
// 门控未启用时本文件的解析函数仍存在但 Init 不开只读池、路由全部回退原调用面，
// 行为与基线（5972d5cb）逐字节一致。

package database

import (
	"context"
	"os"
	"strconv"

	"gorm.io/gorm"
)

// 分流门控与读池容量的环境变量名
const (
	// EnvPoolRWSplit 连接池读写分流开关：值恰为 "1" 时启用（其余取值一律关闭，
	// 与 LIBSQ_PROBE_DIR 的非空即启用的宽松口径不同——分流改变连接架构，从严）
	EnvPoolRWSplit = "LIBSQ_POOL_RW"
	// EnvROConns 只读池连接数上限：正整数；未设置/非法/非正时取 defaultROConns，
	// 超过 maxROConns 截断到 maxROConns（正式对照期间由上限扫描确定后固定）
	EnvROConns = "LIBSQ_RO_CONNS"
)

const (
	// defaultROConns 只读池默认连接数。取 4 的理由：桌面端并发读来源为 UI 页面
	// 查询与回收站浏览（Wails 单窗口按页请求，天然并发度低），4 已覆盖其实际
	// 并发而不会把 WAL 读快照数量摊大；每条读连接是一份 wal-index shm 映射与
	// temp_store 内存开销，读者越多越容易在检查点推进时滞留旧帧。上限扫描
	// （2/4/8）由后续实机矩阵子代理执行，本默认值仅为首轮可测起点
	defaultROConns = 4
	// maxROConns 环境变量防呆上限：误填超大值时截断，避免读连接无界扇出
	maxROConns = 16
)

// gormReadDB 只读池 GORM 实例：Init 分流启用时建出，其余路径恒为 nil
var gormReadDB *gorm.DB

// poolRWSplitEnabled 分流门控解析（进程启动期由 Init 调用；测试可直接以 t.Setenv 驱动）
func poolRWSplitEnabled() bool {
	return os.Getenv(EnvPoolRWSplit) == "1"
}

// resolveROConns 只读池连接数解析：未设置/非法/非正→默认 4，超上限→截断
func resolveROConns() int {
	raw := os.Getenv(EnvROConns)
	if raw == "" {
		return defaultROConns
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return defaultROConns
	}
	if n > maxROConns {
		return maxROConns
	}
	return n
}

// ReadDB 只读池 GORM 实例（分流未启用时返回 nil）。仅供确认分流状态或需要绕过
// 事务路由的显式只读通道使用；常规仓储读请走 ReadDBFromContext 保持事务优先
func ReadDB() *gorm.DB {
	return gormReadDB
}

// ReadDBFromContext 事务优先的只读路由：
//  1. ctx 携带事务（TxKey）→ 原样返回事务 DB——事务内读写继续走上下文传递的事务
//     连接，读己之写语义与一致性决策不受分流影响（方案 :112 硬约束 2/3）；
//  2. 无事务且分流启用 → 只读池（分配清单内的独立读语义调用）；
//  3. 其余（分流关闭）→ fallback（调用面原有 DB，行为与基线一致）。
//
// 只读池物理上 query_only（连接钩子逐连接强制），误分配的写语句在该池 fail-fast
// 暴露，不会静默改道
func ReadDBFromContext(ctx context.Context, fallback *gorm.DB) *gorm.DB {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return tx
	}
	if gormReadDB != nil {
		return gormReadDB
	}
	return fallback
}
