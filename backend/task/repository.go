package task

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/library-squirrel/backend/base/model"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WorkTaskWriter 作品任务领域行建树写能力（task 模块定义、作品任务领域行仓储实现、装配层注入）。
// 写入收口在仓储侧：主键覆写为所属任务 id、非正任务 id 拒绝
type WorkTaskWriter interface {
	// CreateForTask 为任务 taskID 建作品任务领域行（入参 id 覆写为 taskID）
	CreateForTask(ctx context.Context, taskID int64, wt *domain.WorkTask) error
	// CreateBatchForTask 批量建作品任务领域行（各领域行须已持核心行共享主键）
	CreateBatchForTask(ctx context.Context, wts []*domain.WorkTask) error
	// SaveForTask 全字段 UPSERT 作品任务领域行（通用编辑端点用）
	SaveForTask(ctx context.Context, taskID int64, wt *domain.WorkTask) error
}

// WorkTaskReader 作品任务领域行读取能力（task 模块定义、作品任务领域行仓储实现、装配层注入）
type WorkTaskReader interface {
	// GetById 按共享主键（=所属任务 id）查询领域行
	GetById(ctx context.Context, id int64) (*domain.WorkTask, error)
	// ListByIds 按共享主键集合批量查询领域行（树/分页双查的领域行装配步）
	ListByIds(ctx context.Context, ids []int64) (map[int64]*domain.WorkTask, error)
}

// TaskRepository 任务仓储实现：核心表 task 的读写 + 分享领域行仓储的组合持有；
// 作品任务领域行存取经窄接口注入（建树写/双查读）
type TaskRepository struct {
	*database.BaseRepository[domain.Task]
	workTaskWriter WorkTaskWriter
	workTaskReader WorkTaskReader
	shareTaskRepo  *ShareTaskRepository
}

// NewRepository 创建任务仓储。workTaskWriter/workTaskReader 为作品任务领域行存取能力
// （由作品任务领域行仓储整体实现，装配层注入）
func NewRepository(db *gorm.DB, workTaskWriter WorkTaskWriter, workTaskReader WorkTaskReader) *TaskRepository {
	return &TaskRepository{
		BaseRepository: database.NewBaseRepository[domain.Task](db),
		workTaskWriter: workTaskWriter,
		workTaskReader: workTaskReader,
		shareTaskRepo:  NewShareTaskRepository(db),
	}
}

// GORM 返回底层 GORM DB 实例
func (r *TaskRepository) GORM() *gorm.DB {
	return r.BaseRepository.GORM()
}

// dbFromCtx 从 context 获取事务 DB，无事务时返回默认 DB
func (r *TaskRepository) dbFromCtx(ctx context.Context) *gorm.DB {
	return database.DBFromContext(ctx, r.BaseRepository.GORM())
}

// workTaskLeftJoin 任务查询挂作品任务领域表的左连接：领域列（site_id/plugin_public_id 等）
// 经全限定列名过滤/排序；1:1 共享主键连接不放大行集，无领域行的任务（内置类型）不因连接被过滤
func workTaskLeftJoin() clause.Join {
	return clause.Join{
		Type:  clause.LeftJoin,
		Table: clause.Table{Name: "work_task"},
		ON: clause.Where{Exprs: []clause.Expression{
			clause.Eq{
				Column: clause.Column{Table: "work_task", Name: "id"},
				Value:  clause.Column{Table: clause.CurrentTable, Name: "id"},
			},
		}},
	}
}

// applyTaskQueryClauses 应用任务查询子句：领域表左连接 + 条件 + 排序
func applyTaskQueryClauses(query *gorm.DB, opt *database.QueryOption) *gorm.DB {
	query = query.Clauses(clause.From{Joins: []clause.Join{workTaskLeftJoin()}})
	for _, cond := range opt.Conditions {
		if cond != nil {
			query = query.Clauses(cond)
		}
	}
	for _, order := range opt.OrderBy {
		if order != nil {
			query = query.Clauses(order)
		}
	}
	return query
}

// TaskTreeRows 任务树查询结果：核心行全集 + 领域行按共享主键 id 关联成表
// （无对应领域行的任务——内置类型/父容器——不在 map 中）
type TaskTreeRows struct {
	Tasks      []*domain.Task
	WorkTasks  map[int64]*domain.WorkTask
	ShareTasks map[int64]*domain.ShareTask
}

// QueryParentPage 分页查询父任务
func (r *TaskRepository) QueryParentPage(ctx context.Context, opt *database.PageOption) (*model.Page[domain.Task], error) {
	query := r.GORM().WithContext(ctx).Model(&domain.Task{})

	// 查询是父任务的或者只有单个任务的（根级任务 pid=NULL）
	query = applyTaskQueryClauses(query, &opt.QueryOption).
		Where("task.has_child = 1 OR task.pid IS NULL")

	// 统计总数
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, err
	}

	// 分页
	offset := (opt.Page - 1) * opt.PageSize
	var tasks []*domain.Task
	if err := query.Offset(offset).Limit(opt.PageSize).Find(&tasks).Error; err != nil {
		return nil, err
	}

	return model.NewPage[domain.Task](tasks, total, opt.Page, opt.PageSize), nil
}

// RefreshTaskStatus 刷新父任务状态：按子任务状态聚合重算（运行中→Processing、
// 暂停→Paused、全完成→Finished、全失败→Failed、完成失败混合→PartlyFinished）。
// 仅命中有子行的父任务（has_child=1 且子行数>0）——叶子/独立任务无子行不可聚合，
// 无分支命中时保持原状态（不写 NULL）
func (r *TaskRepository) RefreshTaskStatus(ctx context.Context, taskId int64) (int64, error) {
	// 模板固定：6 处任务 ID + 10 处状态常量全部走绑定参数（决策5）——任意
	// taskId 共享同一 SQL 模板，分类缓存按完整文本命中；聚合 CASE 分支次序与
	// 命中条件语义同原内嵌文本逐字等价
	statement := `
			WITH total AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = ?
			),
			finished AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = ? AND status = ?
			),
			failed AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = ? AND status = ?
			),
			processing AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = ? AND status IN (?, ?)
			),
			paused AS (
				SELECT COUNT(1) AS num FROM task WHERE pid = ? AND status = ?
			)
			UPDATE task SET status = (
				CASE
					WHEN (SELECT num FROM processing) > 0 THEN ?
					WHEN (SELECT num FROM paused) > 0 THEN ?
					WHEN (SELECT num FROM finished) = (SELECT num FROM total) THEN ?
					WHEN (SELECT num FROM failed) = (SELECT num FROM total) THEN ?
					WHEN (SELECT num FROM total) > (SELECT num FROM finished) AND (SELECT num FROM finished) > 0 THEN ?
					ELSE status
				END
			)
			WHERE id = ?
				AND has_child = 1
				AND (SELECT num FROM total) > 0`
	args := []any{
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
		taskId,
	}

	result := r.dbFromCtx(ctx).Exec(statement, args...)
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

// RecomputeParentStatusesFromLeaves 启动时从叶状态重算全部父任务状态（恢复链写完叶终态后的
// 重聚合，单条集合 SQL，不依赖内存计数）。重算中断后再次启动全量重算即可补齐。
func (r *TaskRepository) RecomputeParentStatusesFromLeaves(ctx context.Context) (int64, error) {
	statement := `
		UPDATE task SET status = (
			CASE
				WHEN (SELECT COUNT(1) FROM task c WHERE c.pid = task.id AND c.status IN (?, ?)) > 0 THEN ?
				WHEN (SELECT COUNT(1) FROM task c WHERE c.pid = task.id AND c.status = ?) > 0 THEN ?
				WHEN (SELECT COUNT(1) FROM task c WHERE c.pid = task.id) =
				     (SELECT COUNT(1) FROM task c WHERE c.pid = task.id AND c.status = ?) THEN ?
				WHEN (SELECT COUNT(1) FROM task c WHERE c.pid = task.id) =
				     (SELECT COUNT(1) FROM task c WHERE c.pid = task.id AND c.status = ?) THEN ?
				WHEN (SELECT COUNT(1) FROM task c WHERE c.pid = task.id) >
				     (SELECT COUNT(1) FROM task c WHERE c.pid = task.id AND c.status = ?)
				     AND (SELECT COUNT(1) FROM task c WHERE c.pid = task.id AND c.status = ?) > 0 THEN ?
				ELSE status
			END
		)
		WHERE has_child = 1
		  AND (SELECT COUNT(1) FROM task c WHERE c.pid = task.id) > 0`
	args := []any{
		TaskStatusProcessing, TaskStatusWaiting, TaskStatusProcessing,
		TaskStatusPaused, TaskStatusPaused,
		TaskStatusFinished, TaskStatusFinished,
		TaskStatusFailed, TaskStatusFailed,
		TaskStatusFinished, TaskStatusFinished, TaskStatusPartlyFinished,
	}
	result := r.dbFromCtx(ctx).Exec(statement, args...)
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

// ListParentSummaries 按父任务及子任务状态计数，只返回指定 ID 中有子任务的父任务。
func (r *TaskRepository) ListParentSummaries(ctx context.Context, ids []int64) ([]ParentTaskSummary, error) {
	summaries := make([]ParentTaskSummary, 0, len(ids))
	if len(ids) == 0 {
		return summaries, nil
	}
	var grouped []struct {
		ID     int64
		Status TaskStatusEnum
		Count  int64
	}
	err := r.dbFromCtx(ctx).WithContext(ctx).Table("task AS child").
		Joins("JOIN task AS parent ON parent.id = child.pid AND parent.has_child = 1").
		Where("child.pid IN ?", ids).
		Select("child.pid AS id, child.status, COUNT(*) AS count").
		Group("child.pid, child.status").Scan(&grouped).Error
	if err != nil {
		return nil, err
	}
	countsByID := make(map[int64]*ChildTaskCounts, len(ids))
	for _, group := range grouped {
		counts := countsByID[group.ID]
		if counts == nil {
			counts = &ChildTaskCounts{}
			countsByID[group.ID] = counts
		}
		counts.Add(group.Status, group.Count)
	}
	for id, counts := range countsByID {
		summaries = append(summaries, counts.Summary(id))
	}
	return summaries, nil
}

// SetTaskTreeStatus 设置任务树状态（同时清除 error_message）
func (r *TaskRepository) SetTaskTreeStatus(ctx context.Context, taskIds []int64, status TaskStatusEnum, includeStatus ...TaskStatusEnum) (int64, error) {
	if len(taskIds) == 0 {
		return 0, nil
	}

	// 目标 ID 集一次绑定：json_each 展开为 target 集合，children/parent 两个 CTE
	// 复用同一集合——任意长度 ID 集共享同一固定模板（决策5），且不再受双份 IN
	// 展开的绑定变量上限约束（方案 3.3：21,000 集双展开=42,005>32,766，单绑定后
	// 每形态仅 2/6 个变量）。json_each 由 SQLite ≥3.38 内建 JSON 提供（go-sqlite3
	// 捆绑运行时已随测取证，repository_sql_params_test.go）
	idsJSON, err := json.Marshal(taskIds)
	if err != nil {
		return 0, fmt.Errorf("任务 ID 列表 JSON 序列化失败: %w", err)
	}

	var statement string
	var args []any
	if len(includeStatus) > 0 {
		statement = `
				WITH target(id) AS (
					SELECT value FROM json_each(?)
				),
				children AS (
					SELECT id, has_child FROM task WHERE id IN (SELECT id FROM target) AND has_child = 0
				),
				parent AS (
					SELECT id, has_child FROM task WHERE id IN (SELECT id FROM target) AND has_child = 1
				)
				UPDATE task SET status = ?, error_message = NULL WHERE id IN (
					SELECT id FROM children WHERE status IN (?)
					UNION
					SELECT id FROM parent WHERE status IN (?)
					UNION
					SELECT id FROM task WHERE id IN (SELECT pid FROM children) AND status IN (?)
					UNION
					SELECT id FROM task WHERE pid IN (SELECT id FROM parent) AND status IN (?)
				)`
		args = []any{string(idsJSON), status,
			includeStatus[0], includeStatus[0], includeStatus[0], includeStatus[0]}
	} else {
		statement = `
				WITH target(id) AS (
					SELECT value FROM json_each(?)
				),
				children AS (
					SELECT id, has_child FROM task WHERE id IN (SELECT id FROM target) AND has_child = 0
				),
				parent AS (
					SELECT id, has_child FROM task WHERE id IN (SELECT id FROM target) AND has_child = 1
				)
				UPDATE task SET status = ?, error_message = NULL WHERE id IN (
					SELECT id FROM children
					UNION
					SELECT id FROM parent
					UNION
					SELECT id FROM task WHERE id IN (SELECT pid FROM children)
					UNION
					SELECT id FROM task WHERE pid IN (SELECT id FROM parent)
				)`
		args = []any{string(idsJSON), status}
	}

	result := r.dbFromCtx(ctx).Exec(statement, args...)
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

// 批量状态写入的绑定参数预算：单条 UPDATE 逐行拼 CASE 与 IN 子句，每行固定消耗
// status CASE（id+status）2 个 + error_message CASE（id+errorMessage）2 个 +
// IN（id）1 个 = 5 个绑定参数；SQLite 绑定变量上限为编译期 SQLITE_MAX_VARIABLE_NUMBER
// （SQLite ≥ 3.32 编译默认 32766，go-sqlite3 捆绑运行时同值——单语句 32,770 个参数
// 报 too many SQL variables）。预算在上限下留 64 个余量，语句模板小幅演进（新增
// 公共参数）时不必贴线
const (
	batchSetStatusMaxBindVars    = 32766
	batchSetStatusBindVarsPerRow = 5
	batchSetStatusBindVarsMargin = 64
)

// BatchSetStatusChunkRows 批量状态写入的切级行数上限＝参数预算÷每行参数数向下取整
// ＝ (32766−64)÷5 = 6,540 行（单语句峰值 32,700 个绑定参数）。任何调用方传入的批量
// 都经此切块，单条语句不再触碰 SQLite 绑定变量上限
const BatchSetStatusChunkRows = (batchSetStatusMaxBindVars - batchSetStatusBindVarsMargin) / batchSetStatusBindVarsPerRow

// PartialStatusWriteError 批量状态写入的部分失败与部分缺行：切成的每块为单条 UPDATE
// 语句（SQLite 语句级原子，失败块零行生效），块间顺序执行、单块失败不中断其余块。
// Failed 携带未落库行供调用方原样重试（按行 id 幂等覆盖）；Missing 携带所在块语句已
// 成功提交但目标行不存在的 id（行已被删除，无行可写）——缺行不是写入失败，不得回灌
// 重试（行不会再出现），调用方将对应目标标记为不可确认；Err 为首个失败块的底层错误，
// 仅缺行无失败块时为 nil
type PartialStatusWriteError struct {
	Failed  map[int64]StatusUpdate
	Missing []int64
	Err     error
}

func (e *PartialStatusWriteError) Error() string {
	msg := fmt.Sprintf("批量状态写入 %d 行未落库", len(e.Failed))
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	if len(e.Missing) > 0 {
		msg += fmt.Sprintf("; %d 行不存在（已删除）不可确认", len(e.Missing))
	}
	return msg
}

// Unwrap 仅暴露底层写失败错误：仅缺行（Err==nil）不是可解包的写入错误，调用方按
// Missing 清单单独处置
func (e *PartialStatusWriteError) Unwrap() error { return e.Err }

// BatchSetStatus 批量设置任务状态（同时更新 error_message）。整批按
// BatchSetStatusChunkRows 切成单语句块顺序执行，存在失败块或缺行时返回
// PartialStatusWriteError：Failed 携带全部未落库行（不静默丢行，已成功块保持已提交），
// Missing 携带语句已成功提交但行不存在的 id（行已被删除）——缺行不进 Failed，
// 回灌重试永远不会命中
func (r *TaskRepository) BatchSetStatus(ctx context.Context, statuses map[int64]StatusUpdate) error {
	if len(statuses) == 0 {
		return nil
	}

	// id 升序切块：同输入得同块边界，失败块可原样重试
	ids := make([]int64, 0, len(statuses))
	for id := range statuses {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	var failed map[int64]StatusUpdate
	var missing []int64
	var firstErr error
	for start := 0; start < len(ids); start += BatchSetStatusChunkRows {
		end := min(start+BatchSetStatusChunkRows, len(ids))
		chunkMissing, err := r.execBatchSetStatusChunk(ctx, ids[start:end], statuses)
		if err != nil {
			if firstErr == nil {
				failed = make(map[int64]StatusUpdate, len(ids)-start)
				firstErr = err
			}
			for _, id := range ids[start:end] {
				failed[id] = statuses[id]
			}
			continue
		}
		missing = append(missing, chunkMissing...)
	}
	if firstErr != nil || len(missing) > 0 {
		return &PartialStatusWriteError{Failed: failed, Missing: missing, Err: firstErr}
	}
	return nil
}

// execBatchSetStatusChunk 写入一个块：单条 UPDATE 逐行拼 CASE 同时携带 status 与
// error_message，语句级原子——要么整块提交、要么整块零行生效。语句携带 RETURNING id，
// 受影响行 id 随语句提交一并返回（语句成功＝块已提交，且受影响集合是实际写到的行）；
// 返回目标集中未出现在受影响集合的 id（行已被删除，无行可写）。受影响行数不用语句级
// 计数（RowsAffected 只给总数）推定成功明细——逐 id 核对以受影响集合为准
func (r *TaskRepository) execBatchSetStatusChunk(ctx context.Context, ids []int64, statuses map[int64]StatusUpdate) ([]int64, error) {
	var statusCases, errMsgCases strings.Builder
	args := make([]any, 0, len(ids)*batchSetStatusBindVarsPerRow)
	for range ids {
		statusCases.WriteString("WHEN id = ? THEN ? ")
		errMsgCases.WriteString("WHEN id = ? THEN ? ")
	}
	// status CASE 参数
	for _, id := range ids {
		args = append(args, id, statuses[id].Status)
	}
	// error_message CASE 参数
	for _, id := range ids {
		args = append(args, id, statuses[id].ErrorMessage)
	}
	// IN 子句参数
	for _, id := range ids {
		args = append(args, id)
	}

	statement := "UPDATE task SET status = CASE " + statusCases.String() + "END, error_message = CASE " + errMsgCases.String() + "END WHERE id IN (" + strings.Repeat("?,", len(ids)-1) + "?) RETURNING id"
	rows, err := r.dbFromCtx(ctx).Raw(statement, args...).Rows()
	if err != nil {
		return nil, err
	}
	affected := make(map[int64]struct{}, len(ids))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		affected[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	missing := make([]int64, 0)
	for _, id := range ids {
		if _, ok := affected[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// ListTaskTree 获取任务树列表：核心行圈定（id/pid/has_child/status 条件不变）后按 id 集批量
// 查各类领域行，返回双查组装结构
func (r *TaskRepository) ListTaskTree(ctx context.Context, taskIds []int64, includeStatus ...TaskStatusEnum) (*TaskTreeRows, error) {
	rows := &TaskTreeRows{
		Tasks:      make([]*domain.Task, 0),
		WorkTasks:  make(map[int64]*domain.WorkTask),
		ShareTasks: make(map[int64]*domain.ShareTask),
	}
	if len(taskIds) == 0 {
		return rows, nil
	}

	// 目标 ID 集一次绑定（json_each 展开为 target 集合，children/parent 两个 CTE
	// 复用同一集合）+ 状态值绑定：任意长度 ID 集共享同一固定模板（决策5），不再
	// 受双份 IN 展开的绑定变量上限约束（同 SetTaskTreeStatus 注）
	idsJSON, err := json.Marshal(taskIds)
	if err != nil {
		return nil, fmt.Errorf("任务 ID 列表 JSON 序列化失败: %w", err)
	}

	var statement string
	var args []any
	if len(includeStatus) > 0 {
		statement = `
				WITH target(id) AS (
					SELECT value FROM json_each(?)
				),
				children AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 0 AND status IN (?)
				),
				parent AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 1
				)
				SELECT * FROM children
				UNION
				SELECT * FROM parent
				UNION
				SELECT t.* FROM task t WHERE t.id IN (SELECT pid FROM children)
				UNION
				SELECT t.* FROM task t WHERE t.pid IN (SELECT id FROM parent) AND t.status IN (?)`
		args = []any{string(idsJSON), includeStatus[0], includeStatus[0]}
	} else {
		statement = `
				WITH target(id) AS (
					SELECT value FROM json_each(?)
				),
				children AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 0
				),
				parent AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 1
				)
				SELECT * FROM children
				UNION
				SELECT * FROM parent
				UNION
				SELECT t.* FROM task t WHERE t.id IN (SELECT pid FROM children)
				UNION
				SELECT t.* FROM task t WHERE t.pid IN (SELECT id FROM parent)`
		args = []any{string(idsJSON)}
	}

	if err := r.dbFromCtx(ctx).Raw(statement, args...).Scan(&rows.Tasks).Error; err != nil {
		return nil, err
	}
	if len(rows.Tasks) == 0 {
		return rows, nil
	}

	// 按 id 集批量查领域行（ELIMINATE_N_PLUS_1_QUERY：一次各类单查）
	allIds := make([]int64, 0, len(rows.Tasks))
	for _, t := range rows.Tasks {
		allIds = append(allIds, t.GetID())
	}
	workTasks, err := r.workTaskReader.ListByIds(ctx, allIds)
	if err != nil {
		return nil, err
	}
	shareTasks, err := r.shareTaskRepo.ListByIds(ctx, allIds)
	if err != nil {
		return nil, err
	}
	rows.WorkTasks = workTasks
	rows.ShareTasks = shareTasks
	return rows, nil
}

// ListTaskTreeCore 获取任务树核心行列表：只查 task 核心行（任务运行时控制面的树加载路径——
// 领域数据由执行面策略按 taskId 自取）。行圈定条件与 ListTaskTree 一致（id/pid/has_child/
// includeStatus 展开），不含领域行双查
func (r *TaskRepository) ListTaskTreeCore(ctx context.Context, taskIds []int64, includeStatus ...TaskStatusEnum) ([]*domain.Task, error) {
	if len(taskIds) == 0 {
		return make([]*domain.Task, 0), nil
	}

	// 目标 ID 集一次绑定 + 状态值绑定：任意长度 ID 集共享同一固定模板（决策5，
	// 同 SetTaskTreeStatus/ListTaskTree 注——json_each 单绑定不随 ID 集长度变化）
	idsJSON, err := json.Marshal(taskIds)
	if err != nil {
		return nil, fmt.Errorf("任务 ID 列表 JSON 序列化失败: %w", err)
	}

	var statement string
	var args []any
	if len(includeStatus) > 0 {
		statement = `
				WITH target(id) AS (
					SELECT value FROM json_each(?)
				),
				children AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 0 AND status IN (?)
				),
				parent AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 1
				)
				SELECT * FROM children
				UNION
				SELECT * FROM parent
				UNION
				SELECT t.* FROM task t WHERE t.id IN (SELECT pid FROM children)
				UNION
				SELECT t.* FROM task t WHERE t.pid IN (SELECT id FROM parent) AND t.status IN (?)`
		args = []any{string(idsJSON), includeStatus[0], includeStatus[0]}
	} else {
		statement = `
				WITH target(id) AS (
					SELECT value FROM json_each(?)
				),
				children AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 0
				),
				parent AS (
					SELECT * FROM task WHERE id IN (SELECT id FROM target) AND has_child = 1
				)
				SELECT * FROM children
				UNION
				SELECT * FROM parent
				UNION
				SELECT t.* FROM task t WHERE t.id IN (SELECT pid FROM children)
				UNION
				SELECT t.* FROM task t WHERE t.pid IN (SELECT id FROM parent)`
		args = []any{string(idsJSON)}
	}

	var tasks []*domain.Task
	if err := r.dbFromCtx(ctx).Raw(statement, args...).Scan(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

// ListStatus 查询状态列表
func (r *TaskRepository) ListStatus(ctx context.Context, ids []int64) ([]*domain.Task, error) {
	if len(ids) == 0 {
		return make([]*domain.Task, 0), nil
	}

	var tasks []*domain.Task
	err := r.GORM().WithContext(ctx).Where("id IN ?", ids).Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// ListAllIds 全量任务行 ID 装载（暂存归属判活谓词的批量数据源：启动清扫在先于任何能创建
// 作用域的服务执行，装载时刻的快照即权威）
func (r *TaskRepository) ListAllIds(ctx context.Context) ([]int64, error) {
	var ids []int64
	if err := r.dbFromCtx(ctx).Model(&domain.Task{}).Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// CreateTask 创建任务核心行
func (r *TaskRepository) CreateTask(ctx context.Context, task *domain.Task) error {
	return r.Create(ctx, task)
}

// CreateWorkTaskForTask 为已落库核心行建作品任务领域行（主键覆写为 taskID；事务感知）
func (r *TaskRepository) CreateWorkTaskForTask(ctx context.Context, taskID int64, wt *domain.WorkTask) error {
	return r.workTaskWriter.CreateForTask(ctx, taskID, wt)
}

// CreateWorkTaskBatch 批量建作品任务领域行（各领域行须已持核心行共享主键）
func (r *TaskRepository) CreateWorkTaskBatch(ctx context.Context, wts []*domain.WorkTask) error {
	return r.workTaskWriter.CreateBatchForTask(ctx, wts)
}

// SaveWorkTaskForTask 全字段 UPSERT 作品任务领域行（通用编辑端点用）
func (r *TaskRepository) SaveWorkTaskForTask(ctx context.Context, taskID int64, wt *domain.WorkTask) error {
	return r.workTaskWriter.SaveForTask(ctx, taskID, wt)
}

// GetWorkTaskById 按共享主键（=所属任务 id）查询作品任务领域行
func (r *TaskRepository) GetWorkTaskById(ctx context.Context, taskID int64) (*domain.WorkTask, error) {
	return r.workTaskReader.GetById(ctx, taskID)
}

// ListWorkTasksByIds 按共享主键集合批量查询作品任务领域行
func (r *TaskRepository) ListWorkTasksByIds(ctx context.Context, ids []int64) (map[int64]*domain.WorkTask, error) {
	return r.workTaskReader.ListByIds(ctx, ids)
}

// ListChildrenTask 查询子任务列表
func (r *TaskRepository) ListChildrenTask(ctx context.Context, pid int64) ([]*domain.Task, error) {
	var tasks []*domain.Task
	err := r.GORM().WithContext(ctx).Where("pid = ?", pid).Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// ListBySiteAndSiteWorkID 根据站点和站点作品ID查询关联任务列表（按创建时间倒序）。
// 站点身份列在作品任务领域行，经共享主键左连接过滤
func (r *TaskRepository) ListBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) ([]*domain.Task, error) {
	var tasks []*domain.Task
	err := r.GORM().WithContext(ctx).Model(&domain.Task{}).
		Clauses(clause.From{Joins: []clause.Join{workTaskLeftJoin()}}).
		Where("work_task.site_id = ? AND work_task.site_work_id = ?", siteId, siteWorkId).
		Order("work_task.create_time DESC").
		Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// QueryChildrenTaskPage 查询子任务分页
func (r *TaskRepository) QueryChildrenTaskPage(ctx context.Context, opt *database.PageOption) (*model.Page[domain.Task], error) {
	query := r.GORM().WithContext(ctx).Model(&domain.Task{})
	query = applyTaskQueryClauses(query, &opt.QueryOption)

	// 统计总数
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, err
	}

	// 分页
	offset := (opt.Page - 1) * opt.PageSize
	var tasks []*domain.Task
	if err := query.Offset(offset).Limit(opt.PageSize).Find(&tasks).Error; err != nil {
		return nil, err
	}

	return model.NewPage[domain.Task](tasks, total, opt.Page, opt.PageSize), nil
}

// ListSchedule 查询任务进度列表
func (r *TaskRepository) ListSchedule(ctx context.Context, ids []int64) ([]*domain.Task, error) {
	return r.ListStatus(ctx, ids)
}

// ListCreationGuardRows 创建状态守卫数据源：按任务 ID 集查核心行，并连带各行的所属父行
// （id IN 集合 ∪ pid IN (SELECT pid FROM task WHERE id IN 集合)）——执行/删除入口按请求任务 ID
// 解析所属父任务后核对创建状态，一次查询取齐两级行。事务感知（删除事务内复检走同一方法）。
// 与删除链同款分片：请求行 id 与 pid 子查询两份 IN 列表同片展开，单语句绑定参数保持远低于
// SQLite 变量上限；按 id 去重（同一行可能同时命中请求集与父行集）
func (r *TaskRepository) ListCreationGuardRows(ctx context.Context, taskIds []int64) ([]*domain.Task, error) {
	if len(taskIds) == 0 {
		return make([]*domain.Task, 0), nil
	}
	db := r.dbFromCtx(ctx).WithContext(ctx)
	seen := make(map[int64]struct{}, len(taskIds))
	rows := make([]*domain.Task, 0, len(taskIds))
	for _, shard := range shardInt64IDs(taskIds, deleteIDShardSize) {
		var shardRows []*domain.Task
		if err := db.Raw(
			// id 集与 pid 子查询两份 IN 列表绑定参数展开（同片复用同一切片），
			// 单语句 2×片长 ≤ 8000 变量，保持远低于 SQLite 上限；执行期 GORM 展开
			// 为逐位占位符，模板随片长分化（整片/余数片各一=可变长占位符模板类，
			// 同删除链既有批长纪律）
			`SELECT * FROM task WHERE id IN ? OR id IN (SELECT pid FROM task WHERE id IN ?)`,
			shard, shard).Scan(&shardRows).Error; err != nil {
			return nil, err
		}
		for _, row := range shardRows {
			if _, dup := seen[row.GetID()]; dup {
				continue
			}
			seen[row.GetID()] = struct{}{}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// UpdateCreationStatus 批量改写父任务创建状态（创建中→可执行的收尾、创建中→待清理的放弃登记）。
// 仅命中当前仍处 expected 状态的行——状态迁移按单义方向推进，已开放执行的树不会被后续放弃
// 登记改写。事务感知（收尾更新与最后一批子行写入同一事务）；IN 列表按删除链同款分片，
// 多树交错流的大父任务集不触 SQLite 变量上限
func (r *TaskRepository) UpdateCreationStatus(ctx context.Context, parentIds []int64, expected int, next int) error {
	if len(parentIds) == 0 {
		return nil
	}
	for _, shard := range shardInt64IDs(parentIds, deleteIDShardSize) {
		if err := r.dbFromCtx(ctx).Model(&domain.Task{}).
			Where("id IN ? AND creation_status = ?", shard, expected).
			Update("creation_status", next).Error; err != nil {
			return err
		}
	}
	return nil
}

// deleteIDShardSize SQLite 绑定变量分片批大小：SQLITE_MAX_VARIABLE_NUMBER=32766（mattn/go-sqlite3
// 内置 SQLite ≥3.32 默认值），大选择集删除链的全 id IN 列表（如 6.8 万子行级）超限即报
// 「too many SQL variables」整链失败（净室 C 清理实测：resource 引用清理与领域行删除双双超限）。
// 4000/批留足余量（清引用子查询 id/pid 双列表 = 批×2 参数，8000 仍远低于上限），且分片只改
// 语句粒度、不改事务边界——dbFromCtx 纪律与调用方单事务语义不变。包级变量供单测注入缩值
var deleteIDShardSize = 4000

// shardInt64IDs 把 id 列表切为不超过 size 的连续分片（空表返回空切片）
func shardInt64IDs(ids []int64, size int) [][]int64 {
	if size <= 0 {
		size = 1
	}
	shards := make([][]int64, 0, (len(ids)+size-1)/size)
	for start := 0; start < len(ids); start += size {
		end := start + size
		if end > len(ids) {
			end = len(ids)
		}
		shards = append(shards, ids[start:end])
	}
	return shards
}

// ListChildIdsBatch 按父行查下一批实际存在的子任务 ID（id 升序、limit 封顶）：后台分批清理
// 的批次边界数据源——只取现存量、已删子行不回读，清理途中断点后按剩余子行继续。
// 事务感知（批次查询与该批删除同一事务，杜绝跨事务的批间悬空）。
func (r *TaskRepository) ListChildIdsBatch(ctx context.Context, pid int64, limit int) ([]int64, error) {
	if limit <= 0 {
		return nil, nil
	}
	var ids []int64
	if err := r.dbFromCtx(ctx).WithContext(ctx).
		Model(&domain.Task{}).
		Where("pid = ?", pid).
		Order("id ASC").
		Limit(limit).
		Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// ListUnfinishedCreationParentIds 启动接管扫描：以部分索引 idx_task_creation_unfinished
// 圈定创建状态非可执行（创建中/待清理）的父任务行——创建状态仅流式父任务持有非零值，
// 命中行集即未完成的树。启动恢复以索引区间探测圈定接管清单，不扫全表。
func (r *TaskRepository) ListUnfinishedCreationParentIds(ctx context.Context) ([]int64, error) {
	var ids []int64
	if err := r.dbFromCtx(ctx).WithContext(ctx).
		Model(&domain.Task{}).
		Where("creation_status <> ?", domain.TaskCreationExecutable).
		Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// ClearResourceTaskId 批量清空资源行对任务及其子任务的 task_id 引用（置 NULL=非任务产）。
// 任务行删除链的前置步：外键强制下引用未清即删任务行被拒；子任务行同随删除链消亡，引用面一并覆盖。
// resource.task_id 引用 work_task（与 task.id 同值 1:1），此处按 task.id 圈定即可命中同值领域行。
// id 列表按 deleteIDShardSize 分片执行（超 SQLite 绑定变量上限的删除面此前整链失败，见净室 C 实测）
func (r *TaskRepository) ClearResourceTaskId(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	db := r.dbFromCtx(ctx).WithContext(ctx)
	for _, shard := range shardInt64IDs(ids, deleteIDShardSize) {
		if err := db.
			Exec("UPDATE resource SET task_id = NULL WHERE task_id IN (SELECT id FROM task WHERE id IN ? OR pid IN ?)", shard, shard).Error; err != nil {
			return err
		}
	}
	return nil
}

// DeleteTask 删除任务（包含子任务）- 批量删除，返回全量被删任务 ID 集（入参与其子任务，
// 供删除链消费方清理任务级附属物——下载暂存目录键即任务 ID）。
// dbFromCtx 模式：删除链在事务内执行——清 resource.task_id 引用（见 Service.DeleteTask）→
// 删 work_task/share_task/export_task/import_task 领域行 → 删核心行（共享主键 id→task 外键要求领域行先于核心行消亡）。
// 全 id IN 列表按 deleteIDShardSize 分片循环删除（6.8 万子行级此前超 SQLite 绑定变量上限整链失败），
// 事务边界不变
func (r *TaskRepository) DeleteTask(ctx context.Context, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	db := r.dbFromCtx(ctx).WithContext(ctx)

	// 子任务核心行 id 集（其领域行随删除链一并消亡）——pid IN 圈定同按分片执行
	var childIds []int64
	for _, shard := range shardInt64IDs(ids, deleteIDShardSize) {
		var shardChildIds []int64
		if err := db.Model(&domain.Task{}).Where("pid IN ?", shard).Pluck("id", &shardChildIds).Error; err != nil {
			return nil, err
		}
		childIds = append(childIds, shardChildIds...)
	}
	allIds := ids
	if len(childIds) > 0 {
		allIds = append(append([]int64{}, ids...), childIds...)
	}

	// 领域行先删：共享主键外键（id→task）下，核心行先删会被在册领域行拒绝
	for _, shard := range shardInt64IDs(allIds, deleteIDShardSize) {
		if err := db.Where("id IN ?", shard).Delete(&domain.WorkTask{}).Error; err != nil {
			return nil, err
		}
		if err := db.Where("id IN ?", shard).Delete(&domain.ShareTask{}).Error; err != nil {
			return nil, err
		}
		if err := db.Where("id IN ?", shard).Delete(&domain.ExportTask{}).Error; err != nil {
			return nil, err
		}
		if err := db.Where("id IN ?", shard).Delete(&domain.ImportTask{}).Error; err != nil {
			return nil, err
		}
	}

	// 先删除所有子任务核心行，再删除主任务核心行（pid/id IN 圈定同按分片执行）
	for _, shard := range shardInt64IDs(ids, deleteIDShardSize) {
		if err := db.Where("pid IN ?", shard).Delete(&domain.Task{}).Error; err != nil {
			return nil, err
		}
	}
	for _, shard := range shardInt64IDs(ids, deleteIDShardSize) {
		if err := db.Where("id IN ?", shard).Delete(&domain.Task{}).Error; err != nil {
			return nil, err
		}
	}
	return allIds, nil
}
