package download

// 停止窗口复现基线与同代契约违规收口锚点。
//
// 现行实现顺序：查重 → CreateWorkInfo → SaveWorkInfo（独立事务，立即提交作品行）→ Start 取流
// → 提交期落资源。用户停止发生在取流/下载窗口时，先保存的作品行不会随停止撤销，留下无资源、
// 无挂载的空作品。改为「先取流并关闭、后取信息、提交期同事务写入」后，本文件的基线用例应
// 改写为目标态断言。

import (
	"context"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/duplicate"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// stopWindowBaselineExec 复现停止落在取流窗口的插件执行器：CreateWorkInfo 返回合规信息，
// Start 一被调用就取消执行上下文（用户停止）并返回 ctx.Err()。
type stopWindowBaselineExec struct {
	cancel func()
	calls  []string
}

func (e *stopWindowBaselineExec) CreateWorkInfo(ctx context.Context, task *entity.Task, workTask *entity.WorkTask) (*sdkdto.WorkResponse, error) {
	e.calls = append(e.calls, "CreateWorkInfo")
	return fakeWorkResponseFor(workTask), nil
}

func (e *stopWindowBaselineExec) Start(ctx context.Context, task *entity.Task, workTask *entity.WorkTask, storeRoles []string) ([]*sdkdto.StoreSpec, *sdkdto.WorkResponse, error) {
	e.calls = append(e.calls, "Start")
	e.cancel()
	return nil, nil, ctx.Err()
}

func (e *stopWindowBaselineExec) Pause(ctx context.Context, param *sdkdto.TaskResParam) error {
	return nil
}
func (e *stopWindowBaselineExec) Stop(ctx context.Context, param *sdkdto.TaskResParam) error {
	return nil
}
func (e *stopWindowBaselineExec) Resume(ctx context.Context, param *sdkdto.TaskResumeParam) ([]*sdkdto.StoreSpec, *sdkdto.WorkResponse, error) {
	return nil, nil, nil
}

// TestStopWindowBaseline_WorkInfoSavedBeforeStream 复现基线：新作品+资源的任务，
// CreateWorkInfo/SaveWorkInfo 先于 Start 完成；用户停止落在 Start 窗口时板块组合按中断交回
// 控制面（不失败终结），但作品信息已保存（workId=100、保存 1 次），本任务没有任何资源提交。
func TestStopWindowBaseline_WorkInfoSavedBeforeStream(t *testing.T) {
	exec := &stopWindowBaselineExec{}
	saver := &stubWorkInfoSaver{savedWorkId: 100}
	sess, h, cancel := newComboSession(300,
		runMode{workInfo: true, storeScope: storeScope{kind: scopeSelected, roles: []string{entity.StoreTypeImage}}},
		&fakeDupChecker{result: duplicate.DuplicateCheckResult{Class: duplicate.DuplicateMiss}},
		&fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}}, nil, saver, nil)
	defer cancel()
	exec.cancel = cancel
	sess.pluginExec = exec

	res := sess.runSectionCombo()

	if res != comboInterrupted {
		t.Fatalf("停止落于取流窗口应返回中断交控制面，实际 %d", res)
	}
	// 现行调用顺序基线（目标态为先 Start 取流、关闭后再 CreateWorkInfo）
	if len(exec.calls) != 2 || exec.calls[0] != "CreateWorkInfo" || exec.calls[1] != "Start" {
		t.Fatalf("现行调用顺序基线应为 [CreateWorkInfo Start]，实际 %v", exec.calls)
	}
	if saver.calls != 1 || sess.workId != 100 {
		t.Fatalf("取流前 SaveWorkInfo 已保存作品（calls=%d workId=%d），停止窗口内不撤销", saver.calls, sess.workId)
	}
	if h.failed || h.skipped() {
		t.Fatalf("停止应经中断交控制面，不应失败或跳过收口（failed=%v skipped=%v）", h.failed, h.skipped())
	}
}

// TestCreateWorkInfoContractViolation_PluginError 同代（26）违规应答按插件错误收口：空应答、
// 空作品、缺身份、身份与任务不一致、缺作品名时均报插件错误，且不保存作品（SaveWorkInfo 零调用）、
// 不调用 Start（无取流应答可回退、无正式资源写入）。
func TestCreateWorkInfoContractViolation_PluginError(t *testing.T) {
	name := "作品名"
	id := "sw1"
	other := "another-work"
	cases := []struct {
		name     string
		workResp *sdkdto.WorkResponse
		want     string
	}{
		{name: "应答为 nil", workResp: nil, want: "缺少作品信息"},
		{name: "Work 为 nil", workResp: &sdkdto.WorkResponse{}, want: "缺少作品信息"},
		{name: "缺少站点侧作品身份", workResp: &sdkdto.WorkResponse{Work: &sdkdto.WorkDTO{SiteWorkName: &name}}, want: "缺少站点侧作品身份"},
		{name: "作品身份与任务不一致", workResp: &sdkdto.WorkResponse{Work: &sdkdto.WorkDTO{SiteWorkId: &other, SiteWorkName: &name}}, want: "不一致"},
		{name: "缺少作品名", workResp: &sdkdto.WorkResponse{Work: &sdkdto.WorkDTO{SiteWorkId: &id}}, want: "缺少作品名"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakePluginExec{workResp: tc.workResp, workRespSet: true}
			saver := &stubWorkInfoSaver{savedWorkId: 100}
			sess, h, cancel := newComboSession(300,
				runMode{workInfo: true, storeScope: storeScope{kind: scopeSelected, roles: []string{entity.StoreTypeImage}}},
				&fakeDupChecker{result: duplicate.DuplicateCheckResult{Class: duplicate.DuplicateMiss}},
				&fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}}, nil, saver, nil)
			defer cancel()
			sess.pluginExec = exec

			res := sess.runSectionCombo()

			if res != comboFinished {
				t.Fatalf("违规应答应经失败终态收口，实际 %d", res)
			}
			if !h.failed || !strings.Contains(h.failMsg, "插件错误") || !strings.Contains(h.failMsg, tc.want) {
				t.Fatalf("应报含「插件错误」与原因「%s」的失败，实际 failed=%v msg=%q", tc.want, h.failed, h.failMsg)
			}
			if saver.calls != 0 {
				t.Fatalf("违规应答不得保存作品，SaveWorkInfo 被调 %d 次", saver.calls)
			}
			if exec.startCalls != 0 {
				t.Fatalf("违规应答不得回退到 Start 取流应答，Start 被调 %d 次", exec.startCalls)
			}
			if len(exec.calls) != 1 || exec.calls[0] != "CreateWorkInfo" {
				t.Fatalf("违规应答应止于 CreateWorkInfo，实际调用 %v", exec.calls)
			}
		})
	}
}
