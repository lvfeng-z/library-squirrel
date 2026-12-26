package task

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
)

// 未完成树的后台分批清理：流式创建中断后，父任务以「待清理」状态拦截执行与手动删除，
// 行集删除由本文件的常驻处理循环分批完成。设计要点：
//   - 同一父任务串行处理（循环单 goroutine 逐个出队），处理中的重复登记并入同一完成组；
//   - 每批一个短事务：批内先核对父行仍处待清理，再按父行查下一批实际存在的子任务 ID，
//     复用删除链的引用解除与领域行、核心行删除规则；批间提交归还数据库连接，其他写入
//     （流式落库、手动操作）在批间隙获得执行机会；
//   - 最后一个事务核对无剩余子行后才删除父行，父行消亡即整树清理确认；
//   - 清理反复失败时保留待清理状态并记录父行 ID 与错误，待下次启动接管续清。
const (
	// creationCleanupReceiptWait 放弃回执的清理确认等待上限：流式收尾的调用方（URL 路由/
	// 主动提交回执）最多等清理这么久，超时即按结果待确认透出，清理继续在后台运行
	creationCleanupReceiptWait = 5 * time.Second
)

// creationCleanupBatchSize 每个短事务删除的子行数上限：与流式落库批次同量级，单事务语句
// 粒度小、提交频繁，清理大选择集（10 万子行级）期间给其他写入留出密集的批间窗口。
// 取值尚待大选择集实测校准（交互流畅性与吞吐的平衡点），包级变量供单测注入缩值。
var creationCleanupBatchSize = 2000

// creationCleanupRetryDelays 单父清理失败后的有界退避重试间隔（第 n 次重试前等待第 n 项）。
// 有界=重试总窗口收敛在回执等待上限量级内：窗口内未能清零即放弃本轮、按结果待确认透出，
// 状态保持待清理、下次启动接管续清。包级变量供单测注入缩值。
var creationCleanupRetryDelays = []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond}

// creationCleanupGroup 一次清理登记的完成面：组内全部父任务落定（清零确认 / 无需处理 /
// 本轮放弃）后关闭 done。流式收尾的回执等待与测试的确定性收尾经它等待落定。
type creationCleanupGroup struct {
	mu         sync.Mutex
	pending    int             // 尚未落定的父任务数
	results    map[int64]error // 已落定父任务的处置结果（nil=已确认清零或无需处理）
	settledAll bool            // done 已关闭（防重复关闭；空登记组构造时即全落定）
	done       chan struct{}   // 全部落定后关闭
}

// newCreationCleanupGroup 以登记的父任务集构建完成组；空登记（无可清理面）即组已全落定
func newCreationCleanupGroup(parentIds []int64) *creationCleanupGroup {
	g := &creationCleanupGroup{
		pending: len(parentIds),
		results: make(map[int64]error, len(parentIds)),
		done:    make(chan struct{}),
	}
	if len(parentIds) == 0 {
		g.settledAll = true
		close(g.done)
	}
	return g
}

// settle 落定一个父任务（幂等：重复落定按首记结果保留）
func (g *creationCleanupGroup) settle(parentId int64, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, already := g.results[parentId]; already {
		return
	}
	g.results[parentId] = err
	g.pending--
	if g.pending <= 0 && !g.settledAll {
		g.settledAll = true
		close(g.done)
	}
}

// resultOf 查询单父落定结果：settled=false 表示尚未落定（回执窗口内未确认）
func (g *creationCleanupGroup) resultOf(parentId int64) (error, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	err, settled := g.results[parentId]
	return err, settled
}

// waitSettled 等待组内全部父任务落定或窗口到期（先到者生效）。等待面取调用方上下文与
// 剥离面中仍有效者：调用方上下文存活时尊重其截止时间（与回执窗口取更早者），已取消时
// 改用剥离面按回执窗口等待——在线取消（源 ctx 已作废）的场景回执仍最多等清理一个窗口。
func (g *creationCleanupGroup) waitSettled(ctx context.Context, persistCtx context.Context) {
	base := persistCtx
	if ctx.Err() == nil {
		base = ctx
	}
	waitCtx, cancel := context.WithTimeout(base, creationCleanupReceiptWait)
	defer cancel()
	select {
	case <-g.done:
	case <-waitCtx.Done():
	}
}

// creationCleanupRunner 清理登记表：父任务 FIFO 队列 + 各父任务的完成组观察者。
// 处理循环单 goroutine 串行消费，队列为空时挂起等待 kick 唤醒。
type creationCleanupRunner struct {
	svc   *Service
	mu    sync.Mutex
	queue []int64                           // 待处理父任务（可含重复项，处理幂等）
	watch map[int64][]*creationCleanupGroup // 父任务 → 关注其落定的完成组
	kick  chan struct{}                     // 容量 1 的唤醒信号（队列非空时置位）
	busy  bool                              // 当前是否正在处理一个父任务（waitIdle 判定用）
}

func newCreationCleanupRunner(svc *Service) *creationCleanupRunner {
	return &creationCleanupRunner{
		svc:   svc,
		watch: make(map[int64][]*creationCleanupGroup),
		kick:  make(chan struct{}, 1),
	}
}

// enqueue 登记一批待清理父任务并返回完成组。已在队列中的父任务不重复排队，
// 新完成组并入既有观察者随首次处理一并落定。
func (r *creationCleanupRunner) enqueue(parentIds []int64) *creationCleanupGroup {
	g := newCreationCleanupGroup(parentIds)
	r.mu.Lock()
	for _, id := range parentIds {
		r.watch[id] = append(r.watch[id], g)
		if len(r.watch[id]) == 1 {
			r.queue = append(r.queue, id)
		}
	}
	r.mu.Unlock()
	select {
	case r.kick <- struct{}{}:
	default:
	}
	return g
}

// pop 出队下一个待处理父任务及其完成组观察者；队列空返回 ok=false
func (r *creationCleanupRunner) pop() (int64, []*creationCleanupGroup, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) == 0 {
		return 0, nil, false
	}
	id := r.queue[0]
	r.queue = r.queue[1:]
	groups := r.watch[id]
	delete(r.watch, id)
	return id, groups, true
}

// loop 处理循环：串行清理队列中的父任务，排空后挂起等待下一次登记。
// 清理上下文取 background——放弃树的清理独立于发起流（其调用 ctx 可能已取消），
// 进程存活期间持续推进，进程退出后由下次启动接管续清。
func (r *creationCleanupRunner) loop() {
	for range r.kick {
		for {
			id, groups, ok := r.pop()
			if !ok {
				break
			}
			r.setBusy(true)
			err := r.svc.cleanupAbandonedTree(context.Background(), id)
			r.setBusy(false)
			for _, g := range groups {
				g.settle(id, err)
			}
			if err != nil {
				logger.Log.Errorw("未完成任务树清理反复失败，保留待清理状态待重启接管", "父任务", id, "错误", err)
			}
		}
	}
}

// setBusy 翻转处理占用标志
func (r *creationCleanupRunner) setBusy(busy bool) {
	r.mu.Lock()
	r.busy = busy
	r.mu.Unlock()
}

// waitIdle 等待队列排空且在处理中的父任务落定（测试的确定性收尾用）
func (r *creationCleanupRunner) waitIdle(ctx context.Context) error {
	for {
		r.mu.Lock()
		busy, queued := r.busy, len(r.queue)
		r.mu.Unlock()
		if !busy && queued == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// enqueueCreationCleanup 登记一批已确认放弃的父任务进入后台分批清理，返回完成组供回执
// 等待。处理循环按进程生命周期惰性启动一次。
func (s *Service) enqueueCreationCleanup(parentIds []int64) *creationCleanupGroup {
	if len(parentIds) == 0 {
		return newCreationCleanupGroup(nil)
	}
	s.cleanupOnce.Do(func() {
		s.cleanupRunner = newCreationCleanupRunner(s)
		go s.cleanupRunner.loop()
	})
	return s.cleanupRunner.enqueue(parentIds)
}

// TakeoverAbandonedCreationTrees 重启接管：以部分索引圈定上次运行遗留的未完成创建树
// （创建中=中断残留、待清理=清理未竟），登记为待清理后交后台分批清理续清——清理途中
// 重启后按仍存在的子行继续，不重复已确认清零的部分。须在进程取得同库独占权之后、
// 任何新建任务流与执行入口开放之前调用。登记失败不阻断启动：失败行保持原状态继续
// 拦截执行，下次启动重新接管。
func (s *Service) TakeoverAbandonedCreationTrees(ctx context.Context) error {
	ids, err := s.repo.ListUnfinishedCreationParentIds(ctx)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	// 创建中→待清理的登记转移：仅命中仍处创建中的行；已待清理的行不命中、原样入队续清。
	// 登记失败不回退入队——处理循环在删除前核对状态并补偿登记
	if err := s.repo.UpdateCreationStatus(ctx, ids, int(entity.TaskCreationInProgress), int(entity.TaskCreationPendingCleanup)); err != nil {
		logger.Log.Errorw("遗留创建中树登记待清理失败，交由清理入口补偿登记", "父任务", ids, "错误", err)
	}
	s.enqueueCreationCleanup(ids)
	logger.Log.Infow("启动接管：遗留未完成任务树已登记待清理，交后台分批清理", "父任务", ids)
	return nil
}

// cleanupAbandonedTree 清理单个已放弃的未完成树：登记补偿（创建中→待清理）+ 分批删除
// 子行 + 终事务删除父行。失败按有界退避重试，重试窗口耗尽返回末次错误——调用方（处理
// 循环）记日志保留待清理状态，下次启动接管续清。返回 nil 表示该树已确认清零或无需处理。
func (s *Service) cleanupAbandonedTree(ctx context.Context, parentId int64) error {
	var lastErr error
	for attempt := 0; ; attempt++ {
		err := s.cleanupAbandonedTreeAttempt(ctx, parentId)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt >= len(creationCleanupRetryDelays) {
			return lastErr
		}
		select {
		case <-time.After(creationCleanupRetryDelays[attempt]):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// cleanupAbandonedTreeAttempt 单轮清理尝试：状态核对与登记补偿 → 分批删除子行（每批一个
// 短事务）→ 终事务核对无剩余子行后删除父行。任一步失败整体返回错误，已提交批次不回退
// （断点续清语义）。
func (s *Service) cleanupAbandonedTreeAttempt(ctx context.Context, parentId int64) error {
	// ① 状态核对与登记补偿：行已消亡=此前已清理确认，直通；可执行=树已开放执行（不属于
	// 放弃面），拒绝处理；仍创建中=登记未竟，补偿转移到待清理
	rows, err := s.repo.ListCreationGuardRows(ctx, []int64{parentId})
	if err != nil {
		return err
	}
	rowStatus, found := int(-1), false
	for _, row := range rows {
		if row.GetID() == parentId {
			rowStatus, found = row.CreationStatus, true
			break
		}
	}
	if !found {
		return nil
	}
	switch rowStatus {
	case int(entity.TaskCreationExecutable):
		return nil
	case int(entity.TaskCreationInProgress):
		if err := s.repo.UpdateCreationStatus(ctx, []int64{parentId}, int(entity.TaskCreationInProgress), int(entity.TaskCreationPendingCleanup)); err != nil {
			return err
		}
	}

	// ② 分批删除子行：批内先核对父行仍处待清理（覆盖核对后状态变化），再查批内现存子行、
	// 清资源引用、删领域行与核心行；空批=子行已清零，转入父行删除
	for {
		batchDeleted, empty, err := s.cleanupAbandonedChildrenBatch(ctx, parentId)
		if err != nil {
			return err
		}
		if empty {
			break
		}
		s.cleanupStagingAfterCommit(batchDeleted)
	}

	// ③ 终事务删除父行：核对无剩余子行（防御批间写入的残行）后按删除链规则删除
	var parentDeleted []int64
	if err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.ensureTreePendingCleanup(txCtx, parentId); err != nil {
			return err
		}
		remaining, err := s.repo.ListChildIdsBatch(txCtx, parentId, 1)
		if err != nil {
			return err
		}
		if len(remaining) > 0 {
			return fmt.Errorf("父任务 %d 仍有剩余子行，父行删除延后", parentId)
		}
		if err := s.repo.ClearResourceTaskId(txCtx, []int64{parentId}); err != nil {
			return err
		}
		parentDeleted, err = s.repo.DeleteTask(txCtx, []int64{parentId})
		return err
	}); err != nil {
		return err
	}
	s.cleanupStagingAfterCommit(parentDeleted)
	return nil
}

// cleanupAbandonedChildrenBatch 清理单个子行批次（一个短事务）：返回本批被删 ID 集与
// 是否已无剩余子行（空批信号）。事务内复检父行状态，杜绝核对后状态变化期间的误删。
func (s *Service) cleanupAbandonedChildrenBatch(ctx context.Context, parentId int64) (deleted []int64, empty bool, err error) {
	if err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.ensureTreePendingCleanup(txCtx, parentId); err != nil {
			return err
		}
		batch, err := s.repo.ListChildIdsBatch(txCtx, parentId, creationCleanupBatchSize)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			empty = true
			return nil
		}
		if err := s.repo.ClearResourceTaskId(txCtx, batch); err != nil {
			return err
		}
		deleted, err = s.repo.DeleteTask(txCtx, batch)
		return err
	}); err != nil {
		return nil, false, err
	}
	return deleted, empty, nil
}

// ensureTreePendingCleanup 删除事务内的父行状态复检：行存在且仍处待清理才允许继续删除
// （已开放执行的树与已消亡的行均拒绝——重复调度不误删已完成的树）
func (s *Service) ensureTreePendingCleanup(ctx context.Context, parentId int64) error {
	rows, err := s.repo.ListCreationGuardRows(ctx, []int64{parentId})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.GetID() != parentId {
			continue
		}
		if row.CreationStatus == int(entity.TaskCreationPendingCleanup) {
			return nil
		}
		return fmt.Errorf("父任务 %d 创建状态已变化（当前 %d），跳过清理", parentId, row.CreationStatus)
	}
	return fmt.Errorf("父任务 %d 行已不存在，跳过清理", parentId)
}

// cleanupStagingAfterCommit 批次提交后的任务暂存目录回收：与手动删除链同理置于事务提交后，
// 失败不阻断清理——残留暂存由启动清扫按任务行缺失回收。待清理树从未开放执行、正常无执行
// 暂存，此处为防御性回收
func (s *Service) cleanupStagingAfterCommit(deletedIds []int64) {
	if len(deletedIds) == 0 || s.workDirGetter == nil {
		return
	}
	ids := deletedIds
	if s.commitProtection != nil {
		if s.commitProtection.GloballyBlocked() {
			logger.Log.Warnw("下载提交保护范围不确定，暂缓创建清理链的暂存回收", "任务数", len(deletedIds))
			return
		}
		ids = make([]int64, 0, len(deletedIds))
		for _, id := range deletedIds {
			if s.commitProtection.TaskProtected(id) {
				logger.Log.Infow("任务存在未收口下载提交记录，保留其暂存作用域", "任务", id)
				continue
			}
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			return
		}
	}
	if err := CleanupStagingByTaskIds(s.workDirGetter(), ids); err != nil {
		logger.Log.Warnw("清理被删任务下载暂存目录失败", "错误", err)
	}
}
