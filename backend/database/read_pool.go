// 连接池读写分流（方案阶段3实验二/三引入；阶段4 终验通过并经用户批准默认启用）：
// 「单写连接 + 有限独立只读连接」。写池承载全部写入与事务（SetMaxOpenConns(1) 不变）；
// 只读池仅承接分配清单内具备明确独立读语义的调用（见
// ai/tools/testing/runs/20261217-大批量任务执行吞吐/stage3-pool/design.md）。
// LIBSQ_POOL_RW 取明确「关」值（0/false/off/no，大小写不敏感）时显式关闭：Init 不开
// 只读池、路由全部回退原调用面，行为与基线（5972d5cb）逐字节一致。

package database

import (
	"context"
	"os"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// 分流门控与读池容量的环境变量名
const (
	// EnvPoolRWSplit 连接池读写分流开关：默认启用（阶段4 转正）；取明确「关」值
	// （0/false/off/no，大小写不敏感）时显式关闭回退单连接基线，其余取值（含未设置
	// 与 "1"）均为启用——回退面收口在「显式关得掉」，与 LIBSQ_SORT_AGG 同一口径
	EnvPoolRWSplit = "LIBSQ_POOL_RW"
	// EnvROConns 只读池连接数上限：正整数；未设置/非法/非正时取 defaultROConns，
	// 超过 maxROConns 截断到 maxROConns（默认值与上限的取值依据见下方常量注释）
	EnvROConns = "LIBSQ_RO_CONNS"
)

const (
	// defaultROConns 只读池默认连接数。取 4 的理由：桌面端并发读来源为 UI 页面
	// 查询与回收站浏览（Wails 单窗口按页请求，天然并发度低），4 已覆盖其实际
	// 并发而不会把 WAL 读快照数量摊大；每条读连接是一份 wal-index shm 映射与
	// temp_store 内存开销，读者越多越容易在检查点推进时滞留旧帧。容量经阶段3
	// 实机矩阵上限扫描（2/4/8）采纳 4，阶段4 终验沿用并随分流一并默认启用
	defaultROConns = 4
	// maxROConns 环境变量防呆上限：误填超大值时截断，避免读连接无界扇出
	maxROConns = 16
)

// gormReadDB 只读池 GORM 实例：Init 分流启用时建出，其余路径恒为 nil
var gormReadDB *gorm.DB

// poolRWSplitEnabled 分流门控解析（进程启动期由 Init 调用；测试可直接以 t.Setenv 驱动）：
// 默认启用（阶段4 转正）；明确「关」值（0/false/off/no，大小写不敏感）显式关闭回退
// 单连接基线，其余取值（含未设置与 1）均为启用——与 LIBSQ_SORT_AGG 同一口径
func poolRWSplitEnabled() bool {
	switch strings.ToLower(os.Getenv(EnvPoolRWSplit)) {
	case "0", "false", "off", "no":
		return false
	}
	return true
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

// ReadDB 只读池 GORM 实例（分流显式关闭时恒为 nil）。仅供确认分流状态或需要绕过
// 事务路由的显式只读通道使用；常规仓储读请走 ReadDBFromContext 保持事务优先
func ReadDB() *gorm.DB {
	return gormReadDB
}

// ReadDBFromContext 事务优先的只读路由（旧分流的集中兼容入口）：
//  1. 统一访问代理已激活 → 返回带 ctx 的统一业务 GORM 实例，由代理按统一优先级
//     自动选择连接（ctx 带事务恢复事务连接；其余按回调性质/原生 SQL 分类分流读池
//     或写池）——冻结旧分流清单的 13 个执行位置语义由代理整体接管（方案 2.3）；
//  2. ctx 携带事务（TxKey）→ 原样返回事务 DB——事务内读写继续走上下文传递的事务
//     连接，读己之写语义与一致性决策不受分流影响（方案 :112 硬约束 2/3）；
//  3. 无事务且分流启用 → 只读池（分配清单内的独立读语义调用）；
//  4. 其余（分流显式关闭）→ fallback（调用面原有 DB，行为与基线一致）。
//
// 只读池物理上 query_only（连接钩子逐连接强制），误分配的写语句在该池 fail-fast
// 暴露，不会静默改道
func ReadDBFromContext(ctx context.Context, fallback *gorm.DB) *gorm.DB {
	if st := activeAccessRouter.Load(); st != nil {
		// 统一入口带 ctx 返回：ctx 原样保留（取消、截止时间、事务键），代理在
		// 连接选择层恢复事务；返回实例的 ConnPool 仍是代理，事务内结构化写会经
		// BeginTx 显式拒绝（事务内写入的正确调用面是 DBFromContext 取事务实例）
		return st.entry.WithContext(ctx)
	}
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return tx
	}
	if gormReadDB != nil {
		return gormReadDB
	}
	return fallback
}
