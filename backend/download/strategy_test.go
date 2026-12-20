package download

// 首查领域行分流守卫测试（缺陷 todo#110：暂停边界取消误报 fail_no_domain_row）。
//
// 背景：Execute 首查 WorkTasks.GetById 携带 RunCtx——暂停/停止命令的即时 runCancel 命中
// 「入口 gate（taskManager model.go:535）→ 首查」竞态窗口时，查询以 context.Canceled 失败，
// 旧代码把该取消型失败与行真实缺失混在一个分支统一 Fail("任务缺少作品领域数据")，任务被
// 误落 Failed 终态且恢复不可救。修复后三分流：
//  1. 取消型（errors.Is(err, context.Canceled)，含包裹链）→ outcome=paused_interrupted，
//     不上报终态直接返回，交控制面按既有中断收口（暂停→Paused 可恢复推进；停止→Failed
//     "任务被用户停止"）；控制面合流行为由 taskManager 包既有测试锚定
//     （TestBuiltinTaskPauseStopResume 的 interrupt 模式）。
//  2. 行真实缺失（err==nil && wt==nil）→ 既有语义逐字节保持（同文案 Fail）。
//  3. 非取消类查询错误（DB 真实错误）→ 维持现状按缺失同文案收口（不越界改动）。
//
// 测点断言经 probe.ResetForTest 落盘 JSONL 回读（probe 门控为进程级，本包无并行测试）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/taskManager"
)

// stubWorkTaskStore WorkTaskStore 测试替身：按预置返回值应答 GetById（模拟仓储在 ctx 取消/
// 行缺失/DB 错误三种形态下的返回，不触真实 DB），并记录收到的 ctx 供取消态断言
type stubWorkTaskStore struct {
	wt     *entity.WorkTask
	err    error
	gotCtx context.Context // 最近一次 GetById 收到的 ctx
}

func (s *stubWorkTaskStore) GetById(ctx context.Context, id int64) (*entity.WorkTask, error) {
	s.gotCtx = ctx
	return s.wt, s.err
}

// errExecFactory PluginExecFactory 测试替身：恒返回预置错误——用于断言「取消中断后的恢复
// 轮次已推进过首查、到达执行器获取段」（首查即旧缺陷误报点，能过它即证明恢复推进正常）。
// 与 resume_test.go 的 stubExecFactory（恒成功）互补
type errExecFactory struct{ err error }

func (f *errExecFactory) Executor(pluginPublicId string) (PluginExecutor, error) {
	return nil, f.err
}

// readProbeTaskExec 回读测点目录中最后一条 task_exec 事件，取 outcome 与 err_kind 字段
func readProbeTaskExec(t *testing.T, dir string) (outcome, errKind string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读测点目录失败: %v", err)
	}
	var last map[string]any
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("读测点文件失败: %v", err)
		}
		for i, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			if ln == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(ln), &rec); err != nil {
				t.Fatalf("测点第 %d 行非合法 JSON: %v", i+1, err)
			}
			if rec["event"] == "task_exec" {
				last = rec
			}
		}
	}
	if last == nil {
		t.Fatal("测点流中无 task_exec 事件")
	}
	o, _ := last["outcome"].(string)
	k, _ := last["err_kind"].(string)
	return o, k
}

// enableProbe 为单测启用测点落盘（进程级门控，测试串行故安全）；返回事件目录
func enableProbe(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	probe.ResetForTest(dir)
	t.Cleanup(func() { probe.ResetForTest("") })
	return dir
}

// TestExecuteCanceledFirstQueryYieldsToControlPlane 取消型首查失败：不落 Failed、不报
// 「缺少领域数据」，以 paused_interrupted 让位控制面（既有中断收口合流，暂停→Paused 可恢复）
func TestExecuteCanceledFirstQueryYieldsToControlPlane(t *testing.T) {
	probeDir := enableProbe(t)
	h, cancel := newFakeHandle()
	defer cancel()
	cancel() // 模拟暂停/停止 watcher 的即时 runCancel 已命中「gate→首查」竞态窗口
	store := &stubWorkTaskStore{
		// 包裹链形态：真实仓储的 ctx 错误可能经 GORM/driver 包装，errors.Is 须穿透
		err: fmt.Errorf("查询作品任务领域行失败: %w", context.Canceled),
	}
	strat := NewPluginDownloadStrategy(&Deps{WorkTasks: store})

	strat.Execute(h)

	if store.gotCtx == nil || store.gotCtx.Err() == nil {
		t.Fatal("GetById 应收到已取消的 RunCtx（与实机取消注入形态一致）")
	}
	h.mu.Lock()
	failed, finished, failMsg := h.failed, h.finished, h.failMsg
	h.mu.Unlock()
	if failed || finished || failMsg != "" {
		t.Fatalf("取消型首查不得上报任何终态: failed=%v finished=%v failMsg=%q", failed, finished, failMsg)
	}
	// 未上报终态 + RunCtx 已取消 → 控制面 runStrategy 判 runResultPaused（合流暂停收口）
	if h.RunCtx().Err() == nil {
		t.Fatal("RunCtx 应保持取消态，控制面复查才能按中断收口")
	}
	outcome, errKind := readProbeTaskExec(t, probeDir)
	if outcome != "paused_interrupted" {
		t.Fatalf("取消型 outcome 应为 paused_interrupted（不再落 fail_no_domain_row）, 实际 %q", outcome)
	}
	if errKind != "ctx_canceled" {
		t.Fatalf("取消型 err_kind 应为 ctx_canceled, 实际 %q", errKind)
	}
}

// TestExecuteMissingRowKeepsFailSemantics 行真实缺失（err==nil && wt==nil）：既有业务缺失
// 语义逐字节保持——同一文案 Fail，测点 outcome/err_kind 与修复前一致（fail_no_domain_row/none）
func TestExecuteMissingRowKeepsFailSemantics(t *testing.T) {
	probeDir := enableProbe(t)
	h, cancel := newFakeHandle()
	defer cancel()
	store := &stubWorkTaskStore{wt: nil, err: nil}
	strat := NewPluginDownloadStrategy(&Deps{WorkTasks: store})

	strat.Execute(h)

	h.mu.Lock()
	failed, failMsg := h.failed, h.failMsg
	h.mu.Unlock()
	if !failed {
		t.Fatal("行真实缺失应落 Failed（既有语义保持）")
	}
	const wantMsg = "任务缺少作品领域数据"
	if failMsg != wantMsg {
		t.Fatalf("缺失文案应逐字节不变: want %q, got %q", wantMsg, failMsg)
	}
	outcome, errKind := readProbeTaskExec(t, probeDir)
	if outcome != "fail_no_domain_row" || errKind != "none" {
		t.Fatalf("行缺失测点应保持 fail_no_domain_row/none, 实际 %s/%s", outcome, errKind)
	}
}

// TestExecuteNonCancelQueryErrorKeepsStatusQuo 非取消类查询错误（DB 真实错误）：维持现状
// 语义——与行缺失同分支同文案收口，err_kind=other 观测分类保持
func TestExecuteNonCancelQueryErrorKeepsStatusQuo(t *testing.T) {
	probeDir := enableProbe(t)
	h, cancel := newFakeHandle()
	defer cancel()
	store := &stubWorkTaskStore{err: errors.New("database is locked")}
	strat := NewPluginDownloadStrategy(&Deps{WorkTasks: store})

	strat.Execute(h)

	h.mu.Lock()
	failed, failMsg := h.failed, h.failMsg
	h.mu.Unlock()
	if !failed {
		t.Fatal("非取消类查询错误应按现状落 Failed")
	}
	const wantMsg = "任务缺少作品领域数据"
	if failMsg != wantMsg {
		t.Fatalf("现状收口文案应逐字节不变: want %q, got %q", wantMsg, failMsg)
	}
	outcome, errKind := readProbeTaskExec(t, probeDir)
	if outcome != "fail_no_domain_row" || errKind != "other" {
		t.Fatalf("非取消错误测点应保持 fail_no_domain_row/other, 实际 %s/%s", outcome, errKind)
	}
}

// TestExecuteResumeAfterCanceledRoundProgresses 取消后恢复推进单测面（策略层可达层级）：
// 被取消轮次无终态返回后，恢复新轮（重建 RunCtx、领域行在库）应越过首查（旧缺陷误报点）
// 正常推进至执行器获取段——无「缺失领域数据」误报、无重复执行残留
func TestExecuteResumeAfterCanceledRoundProgresses(t *testing.T) {
	probeDir := enableProbe(t)
	// 第一轮：取消中断（无终态）
	h1, cancel1 := newFakeHandle()
	defer cancel1()
	store := &stubWorkTaskStore{err: fmt.Errorf("查询失败: %w", context.Canceled)}
	strat := NewPluginDownloadStrategy(&Deps{WorkTasks: store})
	strat.Execute(h1)
	h1.mu.Lock()
	failed := h1.failed
	h1.mu.Unlock()
	if failed {
		t.Fatal("被取消轮次不得落 Failed")
	}

	// 第二轮（恢复语义）：控制面重建 RunCtx、任务保持 Paused → ResumeRequested 置位形态；
	// 领域行在库（行缺失误报回归探针：若恢复轮误走缺失分支即在此暴露）
	h2, cancel2 := newFakeHandle()
	defer cancel2()
	wt := entity.NewWorkTask(h2.task.GetID())
	wt.PluginPublicID = wt.PluginPublicID // 零值即可，桩执行器不消费
	store2 := &stubWorkTaskStore{wt: wt}
	factoryErr := errors.New("执行器桩错误")
	strat2 := NewPluginDownloadStrategy(&Deps{
		WorkTasks:         store2,
		PluginExecFactory: &errExecFactory{err: factoryErr},
	})
	strat2.Execute(h2)

	h2.mu.Lock()
	failed2, failMsg2 := h2.failed, h2.failMsg
	h2.mu.Unlock()
	if !failed2 {
		t.Fatal("恢复轮应推进到执行器获取段并按桩错误收口（证明已越过首查）")
	}
	wantMsg := fmt.Sprintf("获取插件执行器失败: %v", factoryErr)
	if failMsg2 != wantMsg {
		t.Fatalf("恢复轮推进收口文案不符: want %q, got %q", wantMsg, failMsg2)
	}
	outcome, errKind := readProbeTaskExec(t, probeDir)
	if outcome != "fail_no_executor" {
		t.Fatalf("恢复轮 outcome 应为 fail_no_executor（推进过首查）, 实际 %q", outcome)
	}
	if errKind != "none" {
		t.Fatalf("恢复轮查询应成功（err_kind=none）, 实际 %q", errKind)
	}
}

// 编译期断言：测试替身满足窄接口契约
var (
	_ WorkTaskStore              = (*stubWorkTaskStore)(nil)
	_ PluginExecFactory          = (*stubExecFactory)(nil)
	_ taskManager.StrategyHandle = (*fakeHandle)(nil)
)

// TestWorkTaskRepositoryListPluginIdentities 插件任务身份窄投影：命中行仅回（插件, 条目）
// 两键、缺失行不入结果映射、身份字段为 NULL 的行投影为空串（身份不确定→判定保守通知）。
// 分块循环与批量状态写入同构（start/end 切片顺序执行），块间连续性由 21k 实机矩阵的逐 ID
// 计数复核
func TestWorkTaskRepositoryListPluginIdentities(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	repo := NewWorkTaskRepository(db)
	ctx := context.Background()

	seedTasks := func(t *testing.T, ids ...int64) {
		t.Helper()
		for _, id := range ids {
			seed := entity.NewTask()
			seed.SetID(id)
			seed.TaskName = sql.NullString{String: fmt.Sprintf("任务 %d", id), Valid: true}
			if err := db.Create(seed).Error; err != nil {
				t.Fatalf("建任务核心行 %d 失败: %v", id, err)
			}
		}
	}

	seedTasks(t, 11, 12, 13)
	wtFull := entity.NewWorkTask(11)
	wtFull.PluginPublicID = sql.NullString{String: "com.example.a", Valid: true}
	wtFull.PluginExtensionID = sql.NullString{String: "main", Valid: true}
	wtNoExt := entity.NewWorkTask(12)
	wtNoExt.PluginPublicID = sql.NullString{String: "com.example.b", Valid: true}
	// 任务 13 只建核心行，领域行缺失
	for _, wt := range []*entity.WorkTask{wtFull, wtNoExt} {
		if err := repo.CreateForTask(ctx, wt.GetID(), wt); err != nil {
			t.Fatalf("建领域行 %d 失败: %v", wt.GetID(), err)
		}
	}

	got, err := repo.ListPluginIdentities(ctx, []int64{11, 12, 13, 999})
	if err != nil {
		t.Fatalf("身份投影失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应恰回 2 条命中行(缺失与不存在行不入映射), 实际 %d: %+v", len(got), got)
	}
	full, ok := got[11]
	if !ok || full.PluginPublicId != "com.example.a" || full.PluginExtensionId != "main" {
		t.Fatalf("命中行应回完整身份键, 实际 %+v ok=%v", full, ok)
	}
	noExt, ok := got[12]
	if !ok || noExt.PluginPublicId != "com.example.b" || noExt.PluginExtensionId != "" {
		t.Fatalf("扩展条目 ID 为 NULL 的行应投影为空串, 实际 %+v ok=%v", noExt, ok)
	}
	if _, present := got[13]; present {
		t.Fatal("领域行缺失的任务不应入映射")
	}

	// 空入参零查询直通
	empty, err := repo.ListPluginIdentities(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("空入参应返回空映射, 实际 (%v, %v)", empty, err)
	}
}
