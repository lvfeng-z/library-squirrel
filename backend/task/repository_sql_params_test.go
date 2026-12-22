package task

// 阶段4a 参数化回归锚定（统一数据库访问代理层方案 阶段4 子批 4a）：task 仓储五处
// 直接拼接（任务 ID/状态值内嵌文本）改绑定参数后的等价与边界回归。判据：
//   - 结果等价：新参数化形态与改写前内嵌文本参照形态（本文件逐字重建的 legacy 语句）
//     在同一种子数据上结果一致（写路径经回滚事务差分全表快照，含 RowsAffected）；
//   - 模板复用：同结构不同任务 ID/状态捕获到同一 SQL 模板文本（决策5：缓存键为完整
//     参数化文本，模板逐字相同才命中）；
//   - 边界：空集合（合法零行）、重复 ID、21,000 大集（方案 3.3：双份 IN 展开形态的
//     绑定变量上限原动机规模）、剩余分片批次、失败原子性（取消 ctx 零写入）；
//   - 事务感知：五处调用点在事务 ctx 内沿用事务连接（读己之写；OpenTestDB
//     MaxOpenConns=1 下直用 r.GORM() 会卡死在 Go 连接池，本组用例同时是回归哨）；
//   - 取证：SQLite 版本/SQLITE_MAX_VARIABLE_NUMBER=32766 上限依据与 json_each
//     单绑定复用原型（方案 3.3 预设路径）随测点落证。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"

	"gorm.io/gorm"
)

// errRollbackSentinel 差分测试的回滚哨兵：fn 正常完成后据此回滚（写路径差分不得
// 真实落库污染种子数据；业务错误先 t.Fatalf 再以哨兵回滚）
var errRollbackSentinel = errors.New("差分回滚哨兵")

// runInRollbackTx 在回滚事务内执行 fn：事务实例经 TxKey 注入 ctx（dbFromCtx 取事务
// 连接的生产通路），fn 返回 errRollbackSentinel 触发回滚。MaxOpenConns=1 下任何
// 非 tx 感知的库调用都会卡死在 Go 连接池——本助手同时是事务感知回归哨
func runInRollbackTx(t *testing.T, db *gorm.DB, fn func(txCtx context.Context, tx *gorm.DB) error) {
	t.Helper()
	txErr := db.Transaction(func(tx *gorm.DB) error {
		txCtx := context.WithValue(context.Background(), database.TxKey, tx)
		err := fn(txCtx, tx)
		if err == nil {
			return errRollbackSentinel
		}
		return err
	})
	if txErr == nil {
		t.Fatalf("差分事务应随哨兵错误回滚，实际成功提交（种子数据被污染）")
	}
}

// taskStatusRow task 全表状态快照行（id 排序后逐行比对=写路径结果等价判据）
type taskStatusRow struct {
	ID           int64
	Status       sql.NullInt64
	ErrorMessage sql.NullString
}

func snapshotTaskStatus(t *testing.T, db *gorm.DB) []taskStatusRow {
	t.Helper()
	var rows []taskStatusRow
	if err := db.Raw(`SELECT id, status, error_message FROM task ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatalf("快照 task 表失败: %v", err)
	}
	return rows
}

// ---- 改写前内嵌文本参照形态（阶段4a 参数化前逐字重建，仅供差分） ----

func legacyJoinInt64(ids []int64) string {
	strs := make([]string, len(ids))
	for i, id := range ids {
		strs[i] = fmt.Sprintf("%d", id)
	}
	return strings.Join(strs, ",")
}

func legacyRefreshTaskStatusStatement(taskId int64) string {
	return fmt.Sprintf(`
			WITH total AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = %d
			),
			finished AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = %d AND status = %d
			),
			failed AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = %d AND status = %d
			),
			processing AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = %d AND status IN (%d, %d)
			),
			paused AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = %d AND status = %d
			)
			UPDATE task SET status = (
				CASE
					WHEN (SELECT num FROM processing) > 0 THEN %d
					WHEN (SELECT num FROM paused) > 0 THEN %d
					WHEN (SELECT num FROM finished) = (SELECT num FROM total) THEN %d
					WHEN (SELECT num FROM failed) = (SELECT num FROM total) THEN %d
					WHEN (SELECT num FROM total) > (SELECT num FROM finished) AND (SELECT num FROM finished) > 0 THEN %d
					ELSE status
				END
			)
			WHERE id = %d
				AND has_child = 1
				AND (SELECT num FROM total) > 0`,
		taskId,
		taskId, TaskStatusFinished,
		taskId, TaskStatusFailed,
		taskId, TaskStatusProcessing, TaskStatusWaiting,
		taskId, TaskStatusPaused,
		TaskStatusProcessing,
		TaskStatusPaused,
		TaskStatusFinished,
		TaskStatusFailed,
		TaskStatusPartlyFinished,
		taskId)
}

func legacySetTaskTreeStatusStatement(taskIds []int64, status TaskStatusEnum, includeStatus ...TaskStatusEnum) string {
	idsStr := legacyJoinInt64(taskIds)
	if len(includeStatus) > 0 {
		includeStatusStr := fmt.Sprintf("%d", int(includeStatus[0]))
		return fmt.Sprintf(`
				WITH children AS (
					SELECT id, has_child FROM task WHERE id IN (%s) AND has_child = 0
				),
				parent AS (
					SELECT id, has_child FROM task WHERE id IN (%s) AND has_child = 1
				)
				UPDATE task SET status = %d, error_message = NULL WHERE id IN (
					SELECT id FROM children WHERE status IN (%s)
					UNION
					SELECT id FROM parent WHERE status IN (%s)
					UNION
					SELECT id FROM task WHERE id IN (SELECT pid FROM children) AND status IN (%s)
					UNION
					SELECT id FROM task WHERE pid IN (SELECT id FROM parent) AND status IN (%s)
				)`,
			idsStr, idsStr, status, includeStatusStr, includeStatusStr, includeStatusStr, includeStatusStr)
	}
	return fmt.Sprintf(`
				WITH children AS (
					SELECT id, has_child FROM task WHERE id IN (%s) AND has_child = 0
				),
				parent AS (
					SELECT id, has_child FROM task WHERE id IN (%s) AND has_child = 1
				)
				UPDATE task SET status = %d, error_message = NULL WHERE id IN (
					SELECT id FROM children
					UNION
					SELECT id FROM parent
					UNION
					SELECT id FROM task WHERE id IN (SELECT pid FROM children)
					UNION
					SELECT id FROM task WHERE pid IN (SELECT id FROM parent)
				)`,
		idsStr, idsStr, status)
}

func legacyListTaskTreeStatement(taskIds []int64, includeStatus ...TaskStatusEnum) string {
	idsStr := legacyJoinInt64(taskIds)
	if len(includeStatus) > 0 {
		statusStr := fmt.Sprintf("%d", int(includeStatus[0]))
		return fmt.Sprintf(`
				WITH children AS (
					SELECT * FROM task WHERE id IN (%s) AND has_child = 0 AND status IN (%s)
				),
				parent AS (
					SELECT * FROM task WHERE id IN (%s) AND has_child = 1
				)
				SELECT * FROM children
				UNION
				SELECT * FROM parent
				UNION
				SELECT t.* FROM task t WHERE t.id IN (SELECT pid FROM children)
				UNION
				SELECT t.* FROM task t WHERE t.pid IN (SELECT id FROM parent) AND t.status IN (%s)`,
			idsStr, statusStr, idsStr, statusStr)
	}
	return fmt.Sprintf(`
				WITH children AS (
					SELECT * FROM task WHERE id IN (%s) AND has_child = 0
				),
				parent AS (
					SELECT * FROM task WHERE id IN (%s) AND has_child = 1
				)
				SELECT * FROM children
				UNION
				SELECT * FROM parent
				UNION
				SELECT t.* FROM task t WHERE t.id IN (SELECT pid FROM children)
				UNION
				SELECT t.* FROM task t WHERE t.pid IN (SELECT id FROM parent)`,
		idsStr, idsStr)
}

func legacyListCreationGuardRowsStatement(ids []int64) string {
	idsStr := legacyJoinInt64(ids)
	return fmt.Sprintf(
		`SELECT * FROM task WHERE id IN (%[1]s) OR id IN (SELECT pid FROM task WHERE id IN (%[1]s))`,
		idsStr)
}

// seedSQLParamTree 种状态混合树（has_child 显式 Valid，树圈定条件按 0/1 判定）：
//
//	1  父(Created)    ├2 子(Finished)  ├3 子(Created)
//	10 父(Processing) ├11 子(Paused)   ├12 子(Finished)  ├13 子(Failed)
//	20 父(PartlyFinished) ├21 子(Processing)
//	30 独立叶子(Finished)  31 独立叶子(Processing)
func seedSQLParamTree(t *testing.T, db *gorm.DB) {
	t.Helper()
	rows := []*entity.Task{
		newRefreshTaskRow(1, 0, true, TaskStatusCreated),
		newRefreshTaskRow(2, 1, false, TaskStatusFinished),
		newRefreshTaskRow(3, 1, false, TaskStatusCreated),
		newRefreshTaskRow(10, 0, true, TaskStatusProcessing),
		newRefreshTaskRow(11, 10, false, TaskStatusPaused),
		newRefreshTaskRow(12, 10, false, TaskStatusFinished),
		newRefreshTaskRow(13, 10, false, TaskStatusFailed),
		newRefreshTaskRow(20, 0, true, TaskStatusPartlyFinished),
		newRefreshTaskRow(21, 20, false, TaskStatusProcessing),
		newRefreshTaskRow(30, 0, false, TaskStatusFinished),
		newRefreshTaskRow(31, 0, false, TaskStatusProcessing),
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("种子树失败: %v", err)
	}
}

// assertWriteEquivalence 写路径差分：先以 legacy 内嵌文本、再以新参数化形态各在
// 回滚事务内应用，比对全表快照与 RowsAffected（两形态必须逐行一致）
func assertWriteEquivalence(t *testing.T, db *gorm.DB,
	legacySQL string,
	applyNew func(txCtx context.Context) (int64, error),
	label string) {
	t.Helper()
	var legacySnap, newSnap []taskStatusRow
	var legacyN, newN int64

	runInRollbackTx(t, db, func(_ context.Context, tx *gorm.DB) error {
		res := tx.Exec(legacySQL)
		if res.Error != nil {
			t.Fatalf("%s：legacy 参照执行失败: %v", label, res.Error)
		}
		legacyN = res.RowsAffected
		legacySnap = snapshotTaskStatus(t, tx)
		return errRollbackSentinel
	})
	runInRollbackTx(t, db, func(txCtx context.Context, _ *gorm.DB) error {
		n, err := applyNew(txCtx)
		if err != nil {
			t.Fatalf("%s：新参数化形态执行失败: %v", label, err)
		}
		newN = n
		newSnap = snapshotTaskStatus(t, txCtx.Value(database.TxKey).(*gorm.DB))
		return errRollbackSentinel
	})

	if !reflect.DeepEqual(legacySnap, newSnap) {
		t.Fatalf("%s：改写前后全表快照不等价\nlegacy: %+v\nnew:    %+v", label, legacySnap, newSnap)
	}
	if legacyN != newN {
		t.Fatalf("%s：改写前后 RowsAffected 不等价 legacy=%d new=%d", label, legacyN, newN)
	}
}

// assertReadEquivalence 读路径差分：legacy 内嵌文本 SELECT 与新参数化查询在同库
// 先后执行，按 id 排序后逐行 DeepEqual（语句无 ORDER BY，排序语义=行集等价）
func assertReadEquivalence(t *testing.T, db *gorm.DB,
	legacySQL string,
	applyNew func(ctx context.Context) ([]*entity.Task, error),
	label string) {
	t.Helper()
	var legacyRows []*entity.Task
	if err := db.Raw(legacySQL).Scan(&legacyRows).Error; err != nil {
		t.Fatalf("%s：legacy 参照执行失败: %v", label, err)
	}
	newRows, err := applyNew(context.Background())
	if err != nil {
		t.Fatalf("%s：新参数化形态执行失败: %v", label, err)
	}
	slices.SortFunc(legacyRows, func(a, b *entity.Task) int { return int(a.GetID() - b.GetID()) })
	slices.SortFunc(newRows, func(a, b *entity.Task) int { return int(a.GetID() - b.GetID()) })
	if len(legacyRows) != len(newRows) {
		t.Fatalf("%s：行数不等价 legacy=%d new=%d", label, len(legacyRows), len(newRows))
	}
	for i := range legacyRows {
		if !reflect.DeepEqual(legacyRows[i], newRows[i]) {
			t.Fatalf("%s：第 %d 行不等价\nlegacy: %+v\nnew:    %+v", label, i, legacyRows[i], newRows[i])
		}
	}
}

// TestTaskSQLParamsSQLiteBasisEvidence 上限与 JSON 取证：SQLite 版本、
// SQLITE_MAX_VARIABLE_NUMBER=32766（BatchSetStatusChunkRows=6540 的依据）、
// json_each 目标集合单绑定复用原型（方案 3.3 预设路径：一次绑定、多处复用）
func TestTaskSQLParamsSQLiteBasisEvidence(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}

	var ver string
	if err := db.Raw("SELECT sqlite_version()").Scan(&ver).Error; err != nil {
		t.Fatalf("读取 SQLite 版本失败: %v", err)
	}
	t.Logf("SQLite 版本: %s（JSON1 自 3.38 起内建）", ver)

	var compileOpts []string
	if err := db.Raw("PRAGMA compile_options").Scan(&compileOpts).Error; err != nil {
		t.Fatalf("读取编译选项失败: %v", err)
	}
	varLimitOpt := ""
	for _, opt := range compileOpts {
		if strings.Contains(opt, "MAX_VARIABLE_NUMBER") {
			varLimitOpt = opt
		}
	}
	t.Logf("绑定变量上限编译选项: %q", varLimitOpt)
	if !strings.Contains(varLimitOpt, "32766") {
		t.Fatalf("SQLITE_MAX_VARIABLE_NUMBER 应为 32766（SQLite ≥3.32 默认，go-sqlite3 捆绑运行时同值），实际 %q", varLimitOpt)
	}

	// json_each 原型：按数组序展开全部元素；重复元素经 IN/UNION 集合语义折叠、
	// 空数组零行合法
	var seq []int64
	if err := db.Raw(`SELECT value FROM json_each(?)`, `[11,22,33,22]`).Scan(&seq).Error; err != nil {
		t.Fatalf("json_each 展开失败（捆绑运行时应内建 JSON1）: %v", err)
	}
	if !slices.Equal(seq, []int64{11, 22, 33, 22}) {
		t.Fatalf("json_each 应按数组序展开全部元素，实际 %v", seq)
	}
	var sorted []int64
	if err := db.Raw(`SELECT value FROM json_each(?) ORDER BY value`, `[11,22,33,22]`).Scan(&sorted).Error; err != nil {
		t.Fatalf("json_each 排序展开失败: %v", err)
	}
	if !slices.Equal(sorted, []int64{11, 22, 22, 33}) {
		t.Fatalf("json_each ORDER BY 应得排序序（重复元素保留行），实际 %v", sorted)
	}
	var distinct int64
	if err := db.Raw(`SELECT COUNT(DISTINCT value) FROM json_each(?)`, `[11,22,33,22]`).Scan(&distinct).Error; err != nil {
		t.Fatalf("json_each 去重计数失败: %v", err)
	}
	if distinct != 3 {
		t.Fatalf("json_each 重复元素应折叠为集合语义，实际 distinct=%d", distinct)
	}
	var empty int64
	if err := db.Raw(`SELECT COUNT(*) FROM json_each(?)`, `[]`).Scan(&empty).Error; err != nil {
		t.Fatalf("空数组 json_each 失败: %v", err)
	}
	if empty != 0 {
		t.Fatalf("空数组应展开为零行，实际 %d", empty)
	}

	// target CTE 复用原型：一次绑定，两个子查询引用同一集合
	seedSQLParamTree(t, db)
	var hits int64
	if err := db.Raw(`WITH target(id) AS (SELECT value FROM json_each(?))
			SELECT COUNT(*) FROM task WHERE id IN (SELECT id FROM target)`,
		`[2,3,2]`).Scan(&hits).Error; err != nil {
		t.Fatalf("target CTE 复用原型失败: %v", err)
	}
	if hits != 2 {
		t.Fatalf("target CTE 应命中子行 2,3（重复 ID 折叠），实际 %d", hits)
	}
}

// sqlTemplateCapture 捕获执行期完整 SQL 模板文本（含占位符、不含参数值）——
// 即统一入口分类缓存的键文本来源（Statement.SQL）
type sqlTemplateCapture struct {
	mu     sync.Mutex
	record []string
}

func (c *sqlTemplateCapture) register(t *testing.T, db *gorm.DB) {
	t.Helper()
	capture := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		c.mu.Lock()
		c.record = append(c.record, tx.Statement.SQL.String())
		c.mu.Unlock()
	}
	for _, chain := range []struct {
		label string
		reg   func(string, func(*gorm.DB)) error
	}{
		{"query", db.Callback().Query().Before("gorm:query").Register},
		{"row", db.Callback().Row().Before("gorm:row").Register},
		{"raw", db.Callback().Raw().Before("gorm:raw").Register},
	} {
		if err := chain.reg("sql_params_capture_"+chain.label, capture); err != nil {
			t.Fatalf("注册 SQL 模板捕获回调（%s）失败: %v", chain.label, err)
		}
	}
}

func (c *sqlTemplateCapture) matching(marker string, reject string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, 2)
	for _, sqlText := range c.record {
		if strings.Contains(sqlText, marker) && (reject == "" || !strings.Contains(sqlText, reject)) {
			out = append(out, sqlText)
		}
	}
	return out
}

func assertSameTemplate(t *testing.T, got []string, label string, want int) {
	t.Helper()
	if len(got) != want {
		t.Fatalf("%s：应捕获 %d 条模板，实际 %d 条", label, want, len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i] != got[0] {
			t.Fatalf("%s：不同任务 ID/状态应共享同一模板（决策5），第 %d 条与首条不一致\nfirst:  %s\nother:  %s",
				label, i, got[0], got[i])
		}
	}
}

// TestTaskSQLParamsTemplateReuse 同结构不同任务 ID/状态 → 同一 SQL 模板（决策5）；
// 模板含占位符、不含任何调用方 ID 的十进制字面量
func TestTaskSQLParamsTemplateReuse(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	cap := &sqlTemplateCapture{}
	cap.register(t, db)
	repo := NewRepository(db, newTestWorkTaskStore(db), newTestWorkTaskStore(db))
	ctx := context.Background()
	seedSQLParamTree(t, db)

	// 各方法两形态 × 两次不同输入调用
	if _, err := repo.RefreshTaskStatus(ctx, 1); err != nil {
		t.Fatalf("RefreshTaskStatus(1) 失败: %v", err)
	}
	if _, err := repo.RefreshTaskStatus(ctx, 10); err != nil {
		t.Fatalf("RefreshTaskStatus(10) 失败: %v", err)
	}
	if _, err := repo.SetTaskTreeStatus(ctx, []int64{2, 3}, TaskStatusFinished); err != nil {
		t.Fatalf("SetTaskTreeStatus 无过滤失败: %v", err)
	}
	if _, err := repo.SetTaskTreeStatus(ctx, []int64{10, 11, 13, 555555}, TaskStatusPartlyFinished); err != nil {
		t.Fatalf("SetTaskTreeStatus 无过滤（大哨兵 ID）失败: %v", err)
	}
	if _, err := repo.SetTaskTreeStatus(ctx, []int64{2, 3}, TaskStatusFailed, TaskStatusPaused); err != nil {
		t.Fatalf("SetTaskTreeStatus 含过滤失败: %v", err)
	}
	if _, err := repo.SetTaskTreeStatus(ctx, []int64{10, 20, 9090909}, TaskStatusWaiting, TaskStatusProcessing); err != nil {
		t.Fatalf("SetTaskTreeStatus 含过滤（大哨兵 ID）失败: %v", err)
	}
	if _, err := repo.ListCreationGuardRows(ctx, []int64{2, 3}); err != nil {
		t.Fatalf("ListCreationGuardRows 失败: %v", err)
	}
	if _, err := repo.ListCreationGuardRows(ctx, []int64{10, 11}); err != nil {
		t.Fatalf("ListCreationGuardRows 同片长 失败: %v", err)
	}
	if _, err := repo.ListCreationGuardRows(ctx, []int64{20, 21, 30, 31}); err != nil {
		t.Fatalf("ListCreationGuardRows 片长4 失败: %v", err)
	}
	if _, err := repo.ListCreationGuardRows(ctx, []int64{10, 11, 12, 13, 80808080}); err != nil {
		t.Fatalf("ListCreationGuardRows 片长5（大哨兵 ID）失败: %v", err)
	}
	if _, err := repo.ListTaskTree(ctx, []int64{1}); err != nil {
		t.Fatalf("ListTaskTree 无过滤失败: %v", err)
	}
	if _, err := repo.ListTaskTree(ctx, []int64{10, 20, 555555}); err != nil {
		t.Fatalf("ListTaskTree 无过滤（大哨兵 ID）失败: %v", err)
	}
	if _, err := repo.ListTaskTreeCore(ctx, []int64{1, 10}); err != nil {
		t.Fatalf("ListTaskTreeCore 无过滤失败: %v", err)
	}
	if _, err := repo.ListTaskTreeCore(ctx, []int64{20, 30, 9090909}); err != nil {
		t.Fatalf("ListTaskTreeCore 无过滤（大哨兵 ID）失败: %v", err)
	}
	if _, err := repo.ListTaskTree(ctx, []int64{1, 10}, TaskStatusWaiting); err != nil {
		t.Fatalf("ListTaskTree 含过滤失败: %v", err)
	}
	if _, err := repo.ListTaskTreeCore(ctx, []int64{20, 80808080}, TaskStatusFinished); err != nil {
		t.Fatalf("ListTaskTreeCore 含过滤（大哨兵 ID）失败: %v", err)
	}

	// 刷新：固定模板（6 任务 ID + 10 状态常量全绑定）
	refresh := cap.matching("UPDATE task SET status = (", "")
	assertSameTemplate(t, refresh, "RefreshTaskStatus 模板", 2)
	if !strings.Contains(refresh[0], "pid = ?") {
		t.Fatalf("RefreshTaskStatus 模板应含绑定占位符: %s", refresh[0])
	}

	// 树状态写（无过滤 / 含过滤两形态各自同模板，json_each 单绑定）
	setPlain := cap.matching("UPDATE task SET status = ?, error_message = NULL", "WHERE status IN")
	assertSameTemplate(t, setPlain, "SetTaskTreeStatus 无过滤模板", 2)
	setInclude := cap.matching("WHERE status IN (?)", "")
	assertSameTemplate(t, setInclude, "SetTaskTreeStatus 含过滤模板", 2)
	if !strings.Contains(setPlain[0], "json_each(?)") || !strings.Contains(setInclude[0], "json_each(?)") {
		t.Fatalf("SetTaskTreeStatus 模板应经 json_each 单绑定目标集: %s | %s", setPlain[0], setInclude[0])
	}

	// 树读（ListTaskTree 与 ListTaskTreeCore 同一模板文本，无过滤 4 条 / 含过滤 2 条）
	treePlain := cap.matching("SELECT * FROM children", "AND status IN (?)")
	assertSameTemplate(t, treePlain, "树读无过滤模板", 4)
	treeInclude := cap.matching("has_child = 0 AND status IN (?)", "")
	assertSameTemplate(t, treeInclude, "树读含过滤模板", 2)
	if !strings.Contains(treePlain[0], "json_each(?)") || !strings.Contains(treeInclude[0], "json_each(?)") {
		t.Fatalf("树读模板应经 json_each 单绑定目标集: %s | %s", treePlain[0], treeInclude[0])
	}

	// 创建守卫读：GORM Raw 的切片绑定参数在执行期展开为逐位占位符（=分类缓存
	// 键文本形态）——同片长同模板；不同片长产生不同模板=可变长占位符模板类
	// （既有批长纪律的保留形态，理由随本证据登记：四调用片长 2/2/4/5）
	guard := cap.matching("OR id IN (SELECT pid FROM task WHERE id IN", "")
	if len(guard) != 4 {
		t.Fatalf("ListCreationGuardRows：应捕获 4 条模板（四种片长调用），实际 %d 条", len(guard))
	}
	if guard[0] != guard[1] {
		t.Fatalf("同片长（2 id×2 调用）应共享同一模板：\n%s\n%s", guard[0], guard[1])
	}
	placeholderCounts := []int{strings.Count(guard[0], "?"), strings.Count(guard[2], "?"), strings.Count(guard[3], "?")}
	wantCounts := []int{4, 8, 10} // 语句占位符数=2×片长（id 列表 + pid 子查询两份 IN）
	if !slices.Equal(placeholderCounts, wantCounts) {
		t.Fatalf("守卫读模板占位符数应随片长展开 2×N，实际 %v（期望 %v）", placeholderCounts, wantCounts)
	}
	if strings.Contains(guard[0], "id IN ?") {
		t.Fatalf("守卫读模板应为展开后的绑定参数占位符（非裸 IN ?）: %s", guard[0])
	}

	// 模板不得携带任何调用方 ID 字面量（哨兵 ID 只进绑定参数）
	for _, sqlText := range append(append(append(append(append([]string{}, refresh...), setPlain...), setInclude...), treePlain...), treeInclude...) {
		for _, sentinel := range []string{"555555", "9090909", "80808080"} {
			if strings.Contains(sqlText, sentinel) {
				t.Fatalf("模板携带调用方 ID 字面量 %s: %s", sentinel, sqlText)
			}
		}
	}
}

// TestTaskSQLParamsEquivalence 改写前后结果等价（基线=路由关闭旧路径）：五处改写点
// 各形态 legacy 内嵌文本 vs 新绑定参数，全表快照/行集逐行一致
func TestTaskSQLParamsEquivalence(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	repo := NewRepository(db, newTestWorkTaskStore(db), newTestWorkTaskStore(db))
	seedSQLParamTree(t, db)

	// RefreshTaskStatus：混合状态父树（10：Paused/Finished/Failed → 暂停分支命中）
	assertWriteEquivalence(t, db, legacyRefreshTaskStatusStatement(10),
		func(txCtx context.Context) (int64, error) {
			return repo.RefreshTaskStatus(txCtx, 10)
		}, "RefreshTaskStatus(10)")

	// SetTaskTreeStatus 无过滤：{10} 全树四分支命中
	assertWriteEquivalence(t, db, legacySetTaskTreeStatusStatement([]int64{10}, TaskStatusFinished),
		func(txCtx context.Context) (int64, error) {
			return repo.SetTaskTreeStatus(txCtx, []int64{10}, TaskStatusFinished)
		}, "SetTaskTreeStatus 无过滤 {10}")

	// SetTaskTreeStatus 含过滤：仅 Paused 子行命中（11），父行 10 不动
	assertWriteEquivalence(t, db, legacySetTaskTreeStatusStatement([]int64{10}, TaskStatusFailed, TaskStatusPaused),
		func(txCtx context.Context) (int64, error) {
			return repo.SetTaskTreeStatus(txCtx, []int64{10}, TaskStatusFailed, TaskStatusPaused)
		}, "SetTaskTreeStatus 含过滤 {10}∩Paused")

	// ListTaskTree / ListTaskTreeCore / ListCreationGuardRows 读等价（两形态）
	assertReadEquivalence(t, db, legacyListTaskTreeStatement([]int64{1, 10}),
		func(ctx context.Context) ([]*entity.Task, error) {
			rows, err := repo.ListTaskTree(ctx, []int64{1, 10})
			if err != nil {
				return nil, err
			}
			return rows.Tasks, nil
		}, "ListTaskTree 无过滤 {1,10}")

	assertReadEquivalence(t, db, legacyListTaskTreeStatement([]int64{10, 20}, TaskStatusProcessing),
		func(ctx context.Context) ([]*entity.Task, error) {
			rows, err := repo.ListTaskTree(ctx, []int64{10, 20}, TaskStatusProcessing)
			if err != nil {
				return nil, err
			}
			return rows.Tasks, nil
		}, "ListTaskTree 含过滤 {10,20}∩Processing")

	assertReadEquivalence(t, db, legacyListTaskTreeStatement([]int64{10, 20}),
		func(ctx context.Context) ([]*entity.Task, error) {
			return repo.ListTaskTreeCore(ctx, []int64{10, 20})
		}, "ListTaskTreeCore 无过滤 {10,20}")

	assertReadEquivalence(t, db, legacyListTaskTreeStatement([]int64{1, 10, 20}, TaskStatusFinished),
		func(ctx context.Context) ([]*entity.Task, error) {
			return repo.ListTaskTreeCore(ctx, []int64{1, 10, 20}, TaskStatusFinished)
		}, "ListTaskTreeCore 含过滤 {1,10,20}∩Finished")

	assertReadEquivalence(t, db, legacyListCreationGuardRowsStatement([]int64{2, 3, 10}),
		func(ctx context.Context) ([]*entity.Task, error) {
			return repo.ListCreationGuardRows(ctx, []int64{2, 3, 10})
		}, "ListCreationGuardRows {2,3,10}")
}

// TestTaskSQLParamsGuardShardsEquivalence ListCreationGuardRows 分片等价（剩余批次）：
// deleteIDShardSize 注入 7，20 个请求 ID 跨 7/7/6 三片（含余数片），合并去重结果与
// 不分片的 legacy 全量 IN 参照逐行一致——分片只改语句粒度、不改行集
func TestTaskSQLParamsGuardShardsEquivalence(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	origShard := deleteIDShardSize
	deleteIDShardSize = 7
	t.Cleanup(func() { deleteIDShardSize = origShard })

	repo := NewRepository(db, newTestWorkTaskStore(db), newTestWorkTaskStore(db))
	seedSQLParamTree(t, db)

	// 请求集：种子树全部 11 行 + 9 个不存在 ID = 20 个，跨 3 片
	requestIDs := make([]int64, 0, 20)
	requestIDs = append(requestIDs, 1, 2, 3, 10, 11, 12, 13, 20, 21, 30, 31)
	for i := 0; i < 9; i++ {
		requestIDs = append(requestIDs, 1000+int64(i))
	}

	assertReadEquivalence(t, db, legacyListCreationGuardRowsStatement(requestIDs),
		func(ctx context.Context) ([]*entity.Task, error) {
			return repo.ListCreationGuardRows(ctx, requestIDs)
		}, "ListCreationGuardRows 7/7/6 三片")

	// 命中集=种子树行全集（11 行）：跨片 pid 子查询（子行在片2、父行在片1）不漏行
	got, err := repo.ListCreationGuardRows(context.Background(), requestIDs)
	if err != nil {
		t.Fatalf("分片守卫读失败: %v", err)
	}
	if len(got) != 11 {
		t.Fatalf("分片守卫读应命中种子树 11 行（父行经跨片 pid 子查询并入），实际 %d", len(got))
	}
}

// TestTaskSQLParamsEdgeCases 边界回归：空集合（合法零行）、重复 ID（集合语义折叠）、
// 失败原子性（取消 ctx 零写入）
func TestTaskSQLParamsEdgeCases(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	repo := NewRepository(db, newTestWorkTaskStore(db), newTestWorkTaskStore(db))
	ctx := context.Background()
	seedSQLParamTree(t, db)

	// —— 空集合：合法早退零行（不生成语句，不报错）——
	if n, err := repo.SetTaskTreeStatus(ctx, nil, TaskStatusFinished); err != nil || n != 0 {
		t.Fatalf("空集写应 (0,nil)，实际 (%d,%v)", n, err)
	}
	if rows, err := repo.ListTaskTree(ctx, nil); err != nil || len(rows.Tasks) != 0 || len(rows.WorkTasks) != 0 || len(rows.ShareTasks) != 0 {
		t.Fatalf("空集树读应空双查结构，实际 %+v %v", rows, err)
	}
	if tasks, err := repo.ListTaskTreeCore(ctx, nil); err != nil || len(tasks) != 0 {
		t.Fatalf("空集核心读应空切片，实际 %v %v", tasks, err)
	}
	if rows, err := repo.ListCreationGuardRows(ctx, nil); err != nil || len(rows) != 0 {
		t.Fatalf("空集守卫读应空切片，实际 %v %v", rows, err)
	}
	if n, err := repo.RefreshTaskStatus(ctx, 424242); err != nil || n != 0 {
		t.Fatalf("不存在父任务刷新应 (0,nil)，实际 (%d,%v)", n, err)
	}

	// —— 重复 ID：集合语义折叠，与去重集合结果一致（含改写前参照互证）——
	var dupSnap, uniqSnap, legacyDupSnap []taskStatusRow
	runInRollbackTx(t, db, func(txCtx context.Context, _ *gorm.DB) error {
		n, err := repo.SetTaskTreeStatus(txCtx, []int64{1, 1, 2, 2}, TaskStatusFinished)
		if err != nil {
			t.Fatalf("重复 ID 写失败: %v", err)
		}
		if n != 3 {
			t.Fatalf("重复 ID 写应命中 3 行（父 1+子 2 折叠，子 3 经「父行子行」分支并入），实际 %d", n)
		}
		dupSnap = snapshotTaskStatus(t, txCtx.Value(database.TxKey).(*gorm.DB))
		return errRollbackSentinel
	})
	runInRollbackTx(t, db, func(txCtx context.Context, _ *gorm.DB) error {
		if _, err := repo.SetTaskTreeStatus(txCtx, []int64{1, 2}, TaskStatusFinished); err != nil {
			t.Fatalf("去重集合写失败: %v", err)
		}
		uniqSnap = snapshotTaskStatus(t, txCtx.Value(database.TxKey).(*gorm.DB))
		return errRollbackSentinel
	})
	runInRollbackTx(t, db, func(_ context.Context, tx *gorm.DB) error {
		res := tx.Exec(legacySetTaskTreeStatusStatement([]int64{1, 1, 2}, TaskStatusFinished))
		if res.Error != nil {
			t.Fatalf("legacy 重复 ID 参照失败: %v", res.Error)
		}
		legacyDupSnap = snapshotTaskStatus(t, tx)
		return errRollbackSentinel
	})
	if !reflect.DeepEqual(dupSnap, uniqSnap) || !reflect.DeepEqual(dupSnap, legacyDupSnap) {
		t.Fatalf("重复 ID 与去重集合/legacy 参照结果不等价\ndup:   %+v\nuniq:  %+v\nlegacy: %+v", dupSnap, uniqSnap, legacyDupSnap)
	}

	// —— 失败原子性：取消 ctx 写入失败且零行落库（DBFromContext 带 ctx 的取消传播锚点）——
	before := snapshotTaskStatus(t, db)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := repo.SetTaskTreeStatus(canceled, []int64{1, 2}, TaskStatusFinished); err == nil {
		t.Fatal("取消 ctx 的树状态写应失败")
	}
	if _, err := repo.RefreshTaskStatus(canceled, 1); err == nil {
		t.Fatal("取消 ctx 的刷新写应失败")
	}
	if after := snapshotTaskStatus(t, db); !reflect.DeepEqual(before, after) {
		t.Fatalf("失败写入必须零残留\nbefore: %+v\nafter:  %+v", before, after)
	}
}

// TestTaskSQLParamsBeyondDoubleBindLimit 21,000 大集边界（方案 3.3 命名规模）：
// 双份 IN 展开形态需 2×21,000+5=42,005 个绑定变量（>32,766 上限），json_each 单绑定
// 形态仅 2/6 个变量——五处调用点全量正确、零「too many SQL variables」
func TestTaskSQLParamsBeyondDoubleBindLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	repo := NewRepository(db, newTestWorkTaskStore(db), newTestWorkTaskStore(db))
	ctx := context.Background()

	parent := entity.NewTask()
	parent.TaskName = sql.NullString{String: "21k 父任务", Valid: true}
	parent.HasChild = sql.NullBool{Bool: true, Valid: true}
	parent.Status = int(TaskStatusProcessing)
	if err := db.Create(parent).Error; err != nil {
		t.Fatalf("插父任务失败: %v", err)
	}

	const childCount = 21000
	children := make([]*entity.Task, childCount)
	for i := range children {
		children[i] = entity.NewTask()
		children[i].TaskName = sql.NullString{String: fmt.Sprintf("21k 子任务-%06d", i), Valid: true}
		children[i].Pid = sql.NullInt64{Int64: parent.GetID(), Valid: true}
		children[i].HasChild = sql.NullBool{Bool: false, Valid: true}
		children[i].Status = int(TaskStatusWaiting)
	}
	for start := 0; start < childCount; start += 2000 {
		end := start + 2000
		if end > childCount {
			end = childCount
		}
		if err := db.CreateInBatches(children[start:end], 2000).Error; err != nil {
			t.Fatalf("批量插子任务失败（%d..%d）: %v", start, end, err)
		}
	}

	allIDs := make([]int64, 0, childCount+1)
	allIDs = append(allIDs, parent.GetID())
	for _, tk := range children {
		allIDs = append(allIDs, tk.GetID())
	}

	// 树读：核心行全集（父+子=21,001，UNION 去重）
	core, err := repo.ListTaskTreeCore(ctx, allIDs)
	if err != nil {
		t.Fatalf("21k 核心树读失败（双展开形态此规模必超变量上限）: %v", err)
	}
	if len(core) != childCount+1 {
		t.Fatalf("21k 核心树读应返回 %d 行，实际 %d", childCount+1, len(core))
	}

	// 双查树读（含领域行装配 21,001 id）
	tree, err := repo.ListTaskTree(ctx, allIDs)
	if err != nil {
		t.Fatalf("21k 双查树读失败: %v", err)
	}
	if len(tree.Tasks) != childCount+1 {
		t.Fatalf("21k 双查树读应返回 %d 行，实际 %d", childCount+1, len(tree.Tasks))
	}

	// 守卫读：父行在请求集内且为全部子行的 pid——按 id 去重后恰 21,001
	guardRows, err := repo.ListCreationGuardRows(ctx, allIDs)
	if err != nil {
		t.Fatalf("21k 守卫读失败: %v", err)
	}
	if len(guardRows) != childCount+1 {
		t.Fatalf("21k 守卫读应去重后返回 %d 行，实际 %d", childCount+1, len(guardRows))
	}

	// 树状态写：四分支命中全集 21,001 行（父行经 children.pid 与 parent 两分支重复命中仍计一次）
	n, err := repo.SetTaskTreeStatus(ctx, allIDs, TaskStatusFinished)
	if err != nil {
		t.Fatalf("21k 树状态写失败: %v", err)
	}
	if n != childCount+1 {
		t.Fatalf("21k 树状态写应命中 %d 行，实际 %d", childCount+1, n)
	}
	var finished int64
	if err := db.Raw(`SELECT COUNT(*) FROM task WHERE status = ?`, TaskStatusFinished).Scan(&finished).Error; err != nil {
		t.Fatalf("读回状态失败: %v", err)
	}
	if finished != childCount+1 {
		t.Fatalf("写后全量 Finished 应 %d 行，实际 %d", childCount+1, finished)
	}
}

// TestTaskSQLParamsTransactionAwareness 五处改写点事务感知回归：事务 ctx 内全部调用
// 沿用事务连接（读己之写可见）；MaxOpenConns=1 下直用 r.GORM() 的旧形态会卡死在
// Go 连接池——本用例即其回归哨。哨兵回滚后库内零残留
func TestTaskSQLParamsTransactionAwareness(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	repo := NewRepository(db, newTestWorkTaskStore(db), newTestWorkTaskStore(db))
	seedSQLParamTree(t, db)
	before := snapshotTaskStatus(t, db)

	txErr := database.WithTransactionContext(context.Background(), db, func(tx *gorm.DB) error {
		txCtx := context.WithValue(context.Background(), database.TxKey, tx)

		// 写：树状态 + 批量 RETURNING 写路径（execBatchSetStatusChunk）
		if n, err := repo.SetTaskTreeStatus(txCtx, []int64{10}, TaskStatusFinished); err != nil || n != 4 {
			t.Fatalf("事务内树状态写应命中 4 行，实际 (%d,%v)", n, err)
		}
		if n, err := repo.RefreshTaskStatus(txCtx, 10); err != nil || n != 1 {
			t.Fatalf("事务内刷新应命中 1 行，实际 (%d,%v)", n, err)
		}
		if err := repo.BatchSetStatus(txCtx, map[int64]StatusUpdate{
			11: {Status: TaskStatusFailed, ErrorMessage: sql.NullString{String: "事务内批写", Valid: true}},
		}); err != nil {
			t.Fatalf("事务内批量 RETURNING 写失败: %v", err)
		}

		// 读己之写：同一事务内读到的必须已是新状态
		core, err := repo.ListTaskTreeCore(txCtx, []int64{10})
		if err != nil {
			t.Fatalf("事务内树读失败: %v", err)
		}
		statusByID := make(map[int64]TaskStatusEnum, len(core))
		for _, tk := range core {
			statusByID[tk.GetID()] = TaskStatusEnum(tk.Status)
		}
		if statusByID[11] != TaskStatusFailed {
			t.Fatalf("事务内读己之写失败：11 应为 Failed，实际 %v", statusByID[11])
		}
		if statusByID[12] != TaskStatusFinished {
			t.Fatalf("事务内读己之写失败：12 应为 Finished，实际 %v", statusByID[12])
		}
		guardRows, err := repo.ListCreationGuardRows(txCtx, []int64{11})
		if err != nil || len(guardRows) == 0 {
			t.Fatalf("事务内守卫读失败: %v %v", guardRows, err)
		}

		// 事务内读到的 error_message 须为批写携带值
		for _, tk := range core {
			if tk.GetID() == 11 && (!tk.ErrorMessage.Valid || tk.ErrorMessage.String != "事务内批写") {
				t.Fatalf("事务内批写 error_message 未读己之写: %+v", tk.ErrorMessage)
			}
		}
		return errRollbackSentinel
	})
	if txErr == nil {
		t.Fatal("事务应随哨兵回滚")
	}

	if after := snapshotTaskStatus(t, db); !reflect.DeepEqual(before, after) {
		t.Fatalf("哨兵回滚后必须零残留\nbefore: %+v\nafter:  %+v", before, after)
	}
}

// TestTaskSQLParamsRouterOnEquivalence 统一入口开启两态取证：LIBSQ_ACCESS_ROUTER=1
// 下同一组参数化单项变化的等价断言（写差分/读差分与基线同判据）；统一入口由代理
// 接管入口连接池（物理池身份非直接 *sql.DB）
func TestTaskSQLParamsRouterOnEquivalence(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "1")

	dbPath := filepath.Join(t.TempDir(), "task-sql-params-router-on.db")
	if err := database.Init(dbPath); err != nil {
		t.Fatalf("初始化统一入口底层库失败: %v", err)
	}
	if err := migration.AutoMigrate(database.GetDB()); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	if err := database.ActivateAccessRouter(); err != nil {
		t.Fatalf("激活统一访问代理失败: %v", err)
	}
	defer func() { _ = database.Close() }()

	entry := database.GetDB()
	repo := NewRepository(entry, newTestWorkTaskStore(entry), newTestWorkTaskStore(entry))

	// 统一入口接管断言：兼容入口返回统一实例，ConnPool 非直接物理池
	got := database.ReadDBFromContext(context.Background(), nil)
	if got == nil {
		t.Fatal("代理开启时兼容入口应返回统一入口实例")
	}
	if _, isPhysical := got.Statement.ConnPool.(*sql.DB); isPhysical {
		t.Fatal("代理开启后统一入口 ConnPool 应为代理（非直接物理池）")
	}

	seedSQLParamTree(t, entry)

	// 写路径差分（事务经代理 BeginTx；仓储五处调用点事务感知沿用事务连接）
	assertWriteEquivalence(t, entry, legacyRefreshTaskStatusStatement(10),
		func(txCtx context.Context) (int64, error) {
			return repo.RefreshTaskStatus(txCtx, 10)
		}, "RouterOn RefreshTaskStatus(10)")

	assertWriteEquivalence(t, entry, legacySetTaskTreeStatusStatement([]int64{10}, TaskStatusFinished),
		func(txCtx context.Context) (int64, error) {
			return repo.SetTaskTreeStatus(txCtx, []int64{10}, TaskStatusFinished)
		}, "RouterOn SetTaskTreeStatus 无过滤 {10}")

	assertWriteEquivalence(t, entry, legacySetTaskTreeStatusStatement([]int64{10}, TaskStatusFailed, TaskStatusPaused),
		func(txCtx context.Context) (int64, error) {
			return repo.SetTaskTreeStatus(txCtx, []int64{10}, TaskStatusFailed, TaskStatusPaused)
		}, "RouterOn SetTaskTreeStatus 含过滤 {10}∩Paused")

	// 读路径差分
	assertReadEquivalence(t, entry, legacyListTaskTreeStatement([]int64{1, 10}),
		func(ctx context.Context) ([]*entity.Task, error) {
			rows, err := repo.ListTaskTree(ctx, []int64{1, 10})
			if err != nil {
				return nil, err
			}
			return rows.Tasks, nil
		}, "RouterOn ListTaskTree 无过滤 {1,10}")

	assertReadEquivalence(t, entry, legacyListTaskTreeStatement([]int64{10, 20}),
		func(ctx context.Context) ([]*entity.Task, error) {
			return repo.ListTaskTreeCore(ctx, []int64{10, 20})
		}, "RouterOn ListTaskTreeCore 无过滤 {10,20}")

	assertReadEquivalence(t, entry, legacyListCreationGuardRowsStatement([]int64{2, 3, 10}),
		func(ctx context.Context) ([]*entity.Task, error) {
			return repo.ListCreationGuardRows(ctx, []int64{2, 3, 10})
		}, "RouterOn ListCreationGuardRows {2,3,10}")
}
