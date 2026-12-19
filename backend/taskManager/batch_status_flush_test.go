package taskManager

// 批量状态写入的切块边界与失败语义测试：批量状态更新按 SQLite 绑定变量上限推导的
// 行数上限（task.BatchSetStatusChunkRows）切成单语句块顺序执行——块边界（上限−1/
// 上限/上限+1）、恰在历史单语句失败线（每行 5 参 × 6554 行 = 32,770 参）与远超规模
// （10k/21k）全量落库且语句数/每语句行数精确；单块失败经触发器 RAISE(ABORT) 注入
// 真实数据库错误——失败块整块零行生效（语句级原子，不留半提交）、其余块照常提交，
// 失败行经批刷通道回灌重试直至全部落库（不静默丢行）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/task"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// sqlRecorder 记录经 GORM 执行的 UPDATE 语句文本（切块语句数与每语句行数断言用）
type sqlRecorder struct {
	mu    sync.Mutex
	stmts []string
}

func (r *sqlRecorder) LogMode(level gormlogger.LogLevel) gormlogger.Interface { return r }

func (r *sqlRecorder) Info(context.Context, string, ...interface{})  {}
func (r *sqlRecorder) Warn(context.Context, string, ...interface{})  {}
func (r *sqlRecorder) Error(context.Context, string, ...interface{}) {}

func (r *sqlRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	stmt, _ := fc()
	if strings.Contains(stmt, "UPDATE") {
		r.mu.Lock()
		r.stmts = append(r.stmts, stmt)
		r.mu.Unlock()
	}
}

// snapshot 返回当前记录长度（调用方差分出一次调用产生的语句）
func (r *sqlRecorder) snapshot() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.stmts)
}

// since 返回自 snapshot 之后记录的语句
func (r *sqlRecorder) since(marker int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stmts[marker:]...)
}

// whenCount 统计一条批量状态语句携带的行数：每行在 status 与 error_message 两个
// CASE 中各出现一次 WHEN 子句
func whenCount(stmt string) int {
	return strings.Count(stmt, "WHEN id") / 2
}

// newBatchStatusTestDB 打开测试库（完整迁移 + 单连接内存 SQLite），挂语句记录器后
// 构造任务仓储
func newBatchStatusTestDB(t *testing.T) (*gorm.DB, *task.TaskRepository, *sqlRecorder) {
	t.Helper()
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	rec := &sqlRecorder{}
	db = db.Session(&gorm.Session{Logger: rec})
	return db, task.NewRepository(db, nil, nil), rec
}

// seedTaskRows 写入 n 行任务（id 从 base 起、状态 Created），分批建行避免建行语句
// 自身触碰绑定变量上限
func seedTaskRows(t *testing.T, repo *task.TaskRepository, base int64, n int) {
	t.Helper()
	ctx := context.Background()
	for start := 0; start < n; start += 1000 {
		end := min(start+1000, n)
		batch := make([]*domain.Task, 0, end-start)
		for i := start; i < end; i++ {
			row := domain.NewTask()
			row.SetID(base + int64(i))
			row.Status = int(task.TaskStatusCreated)
			batch = append(batch, row)
		}
		if err := repo.CreateBatch(ctx, batch); err != nil {
			t.Fatalf("写入测试任务行失败: %v", err)
		}
	}
}

// pausedStatuses 全行 → Paused 状态变更；行序号 i%7==0 的行携带 error_message 文案
func pausedStatuses(base int64, n int) map[int64]task.StatusUpdate {
	statuses := make(map[int64]task.StatusUpdate, n)
	for i := 0; i < n; i++ {
		msg := sql.NullString{}
		if i%7 == 0 {
			msg = sql.NullString{String: fmt.Sprintf("暂停样例 %d", base+int64(i)), Valid: true}
		}
		statuses[base+int64(i)] = task.StatusUpdate{Status: task.TaskStatusPaused, ErrorMessage: msg}
	}
	return statuses
}

// readTaskStatuses 读回 [base, base+n) 全部行的状态与错误文案，行数不符即失败
func readTaskStatuses(t *testing.T, db *gorm.DB, base int64, n int) map[int64]task.StatusUpdate {
	t.Helper()
	var rows []struct {
		ID           int64
		Status       int
		ErrorMessage sql.NullString
	}
	if err := db.Raw("SELECT id, status, error_message FROM task WHERE id >= ? AND id < ?", base, base+int64(n)).Scan(&rows).Error; err != nil {
		t.Fatalf("读回任务状态失败: %v", err)
	}
	if len(rows) != n {
		t.Fatalf("读回行数 %d ≠ 预期 %d", len(rows), n)
	}
	out := make(map[int64]task.StatusUpdate, n)
	for _, row := range rows {
		out[row.ID] = task.StatusUpdate{Status: task.TaskStatusEnum(row.Status), ErrorMessage: row.ErrorMessage}
	}
	return out
}

// assertStatuses 逐行核对读回值与期望一致（状态 + 错误文案整体比较）
func assertStatuses(t *testing.T, got map[int64]task.StatusUpdate, want map[int64]task.StatusUpdate) {
	t.Helper()
	for id, u := range want {
		g, ok := got[id]
		if !ok {
			t.Fatalf("行 %d 未落库", id)
		}
		if g != u {
			t.Fatalf("行 %d 落库值 %+v ≠ 期望 %+v", id, g, u)
		}
	}
}

// assertChunkStatements 按切级行数上限核对一次写入产生的语句数与每语句行数
func assertChunkStatements(t *testing.T, stmts []string, rows int) {
	t.Helper()
	wantChunks := (rows + task.BatchSetStatusChunkRows - 1) / task.BatchSetStatusChunkRows
	if len(stmts) != wantChunks {
		t.Fatalf("%d 行应切 %d 条语句, 实际 %d 条", rows, wantChunks, len(stmts))
	}
	for i, stmt := range stmts {
		want := min(task.BatchSetStatusChunkRows, rows-i*task.BatchSetStatusChunkRows)
		if got := whenCount(stmt); got != want {
			t.Fatalf("语句 %d 携带 %d 行 ≠ 期望 %d 行", i, got, want)
		}
	}
}

// plantChunkFailTrigger 建触发器：对 sentinel 行的 UPDATE 直接 RAISE(ABORT)，
// 注入真实数据库层单语句失败（该语句整块回滚，其余语句不受影响）
func plantChunkFailTrigger(t *testing.T, db *gorm.DB, sentinel int64) {
	t.Helper()
	stmt := "CREATE TRIGGER batch_status_fail_guard BEFORE UPDATE ON task WHEN NEW.id = " + strconv.FormatInt(sentinel, 10) + " BEGIN SELECT RAISE(ABORT, '模拟单块写失败'); END;"
	if err := db.Exec(stmt).Error; err != nil {
		t.Fatalf("建失败注入触发器失败: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Exec("DROP TRIGGER IF EXISTS batch_status_fail_guard").Error; err != nil {
			t.Fatalf("清理失败注入触发器失败: %v", err)
		}
	})
}

// TestBatchSetStatus_ChunkBoundaries 切块边界：上限−1/上限/上限+1、恰越历史单语句
// 失败线（6554 行，修复前单语句 32,770 参必失败）、10k/21k 全量落库；语句数与每
// 语句行数按推导上限精确断言，状态与 error_message 逐行核对
func TestBatchSetStatus_ChunkBoundaries(t *testing.T) {
	db, repo, rec := newBatchStatusTestDB(t)
	ctx := context.Background()

	cases := []struct {
		name string
		rows int
	}{
		{"上限减一行", task.BatchSetStatusChunkRows - 1},
		{"恰好上限", task.BatchSetStatusChunkRows},
		{"上限加一行", task.BatchSetStatusChunkRows + 1},
		{"历史单语句失败线", 6554},
		{"一万行", 10000},
		{"两万一千行", 21000},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 各子测试占独立 id 段，同库互不干扰
			base := int64(1_000_000)*(1+int64(i)) + 1
			seedTaskRows(t, repo, base, c.rows)
			statuses := pausedStatuses(base, c.rows)

			marker := rec.snapshot()
			if err := repo.BatchSetStatus(ctx, statuses); err != nil {
				t.Fatalf("批量写入 %d 行失败: %v", c.rows, err)
			}
			assertChunkStatements(t, rec.since(marker), c.rows)
			assertStatuses(t, readTaskStatuses(t, db, base, c.rows), statuses)
		})
	}
}

// TestBatchSetStatus_ChunkFailurePartialCommit 单块失败：中间块经触发器整语句失败——
// 失败块零行生效（无半提交）、其余块照常提交，错误携带恰一块的未落库行，原样重试
// 该块直至全部落库
func TestBatchSetStatus_ChunkFailurePartialCommit(t *testing.T) {
	db, repo, _ := newBatchStatusTestDB(t)
	ctx := context.Background()

	const rows = 2*task.BatchSetStatusChunkRows + 100
	base := int64(50_000_001)
	seedTaskRows(t, repo, base, rows)
	statuses := pausedStatuses(base, rows)

	// 失败哨兵落在中间块（id 升序切块：块1=[base, base+cap)、块2=[base+cap, base+2cap)、
	// 块3=余量 100 行）
	cap := int64(task.BatchSetStatusChunkRows)
	chunk2Lo, chunk2Hi := base+cap, base+2*cap
	plantChunkFailTrigger(t, db, chunk2Lo+cap/2)

	err := repo.BatchSetStatus(ctx, statuses)
	var partial *task.PartialStatusWriteError
	if !errors.As(err, &partial) {
		t.Fatalf("应返回部分失败错误, 实际: %v", err)
	}
	if len(partial.Failed) != int(cap) {
		t.Fatalf("未落库行数 %d ≠ 失败块行数 %d", len(partial.Failed), cap)
	}
	if _, ok := partial.Failed[chunk2Lo+cap/2]; !ok {
		t.Fatalf("失败哨兵行应在其列")
	}
	for id := range partial.Failed {
		if id < chunk2Lo || id >= chunk2Hi {
			t.Fatalf("失败块行 %d 越出中间块 [%d,%d)", id, chunk2Lo, chunk2Hi)
		}
	}

	// 失败块零行生效（不留半提交），其余块已提交
	got := readTaskStatuses(t, db, base, rows)
	for id, u := range statuses {
		if id >= chunk2Lo && id < chunk2Hi {
			if g := got[id]; g.Status != task.TaskStatusCreated {
				t.Fatalf("失败块行 %d 不应提交, 实际 %+v", id, g)
			}
			continue
		}
		if g := got[id]; g != u {
			t.Fatalf("行 %d 应随本批提交, 实际 %+v ≠ 期望 %+v", id, g, u)
		}
	}

	// 撤除故障注入后重试失败块（失败块含哨兵行本身，触发器不撤则重试必然复现同因失败）
	if err := db.Exec("DROP TRIGGER IF EXISTS batch_status_fail_guard").Error; err != nil {
		t.Fatalf("撤除失败注入触发器失败: %v", err)
	}
	if err := repo.BatchSetStatus(ctx, partial.Failed); err != nil {
		t.Fatalf("失败块重试仍失败: %v", err)
	}
	assertStatuses(t, readTaskStatuses(t, db, base, rows), statuses)
}

// TestManagerFlush_FailedChunkRetriedInPlace 批刷通道集成：首轮 flush 单块失败——
// 失败块行回灌批刷通道（其余块已落库、失败块零行生效），通道内重试成功后 pending
// 排空、全量落库（不静默丢行）
func TestManagerFlush_FailedChunkRetriedInPlace(t *testing.T) {
	db, repo, _ := newBatchStatusTestDB(t)
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	const rows = 2*task.BatchSetStatusChunkRows + 100
	base := int64(90_000_001)
	seedTaskRows(t, repo, base, rows)
	statuses := pausedStatuses(base, rows)

	cap := int64(task.BatchSetStatusChunkRows)
	chunk2Lo, chunk2Hi := base+cap, base+2*cap
	plantChunkFailTrigger(t, db, chunk2Lo+cap/2)

	// 逐行进批刷通道（Paused 非终态，错误文案随行传递），手动驱动首轮 flush
	// （flushLoop 对重试轮照常接管）
	for i := 0; i < rows; i++ {
		id := base + int64(i)
		mgr.addToPending(id, task.TaskStatusEnum(TaskStatePaused), statuses[id].ErrorMessage.String)
	}
	mgr.doFlush()

	// 失败块行已回灌通道，且恰为一块（其余块落库成功，不静默丢行）
	pendingSize := func() int {
		mgr.pendingMu.Lock()
		defer mgr.pendingMu.Unlock()
		return len(mgr.pendingStatusUpdates)
	}
	if pendingSize() != int(cap) {
		t.Fatalf("回灌后 pending 应恰为失败块 %d 行, 实际 %d", cap, pendingSize())
	}
	mgr.pendingMu.Lock()
	for id := range mgr.pendingStatusUpdates {
		if id < chunk2Lo || id >= chunk2Hi {
			t.Fatalf("回灌行 %d 越出失败块 [%d,%d)", id, chunk2Lo, chunk2Hi)
		}
	}
	mgr.pendingMu.Unlock()

	// 失败块零行生效，其余块已落库
	got := readTaskStatuses(t, db, base, rows)
	for id, u := range statuses {
		if id >= chunk2Lo && id < chunk2Hi {
			if g := got[id]; g.Status != task.TaskStatusCreated {
				t.Fatalf("失败块行 %d 不应提交, 实际 %+v", id, g)
			}
			continue
		}
		if g := got[id]; g != u {
			t.Fatalf("行 %d 应随首轮提交, 实际 %+v ≠ 期望 %+v", id, g, u)
		}
	}

	// 撤除故障注入：失败块含哨兵行本身，触发器不撤则通道内重试必然复现同因失败
	if err := db.Exec("DROP TRIGGER IF EXISTS batch_status_fail_guard").Error; err != nil {
		t.Fatalf("撤除失败注入触发器失败: %v", err)
	}

	// 重试轮（flushLoop 接管）完成后 pending 排空、全量落库
	deadline := time.Now().Add(10 * time.Second)
	for pendingSize() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("等待批刷重试排空超时, 仍滞留 %d 行", pendingSize())
		}
		time.Sleep(5 * time.Millisecond)
	}
	assertStatuses(t, readTaskStatuses(t, db, base, rows), statuses)
}
