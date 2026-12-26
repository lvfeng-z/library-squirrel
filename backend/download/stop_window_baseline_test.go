package download

// 停止窗口目标态与同代契约违规收口锚点。
//
// 两阶段入库：先 Start/Resume 取流并写满关流，再以仍有效的任务上下文调 CreateWorkInfo，
// 作品信息只在本次会话内存，提交期才与资源同事务保存。用户停止发生在取流/下载窗口时
// 正式库零作品/资源/挂载/入库事件残留；违规应答按插件错误失败且不保存作品。

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/duplicate"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// stopWindowBaselineExec 复现停止落在取流窗口的插件执行器：Start 一被调用就取消执行上下文
// （用户停止）并返回 ctx.Err()。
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

// TestStopDuringStreamFetch_NoWorkPersisted 目标态：新作品+资源任务在 Start 取流窗口被
// 停止——只调用 Start，不调用 CreateWorkInfo/SaveWorkInfo；作品 0 写入、无正式资源。
func TestStopDuringStreamFetch_NoWorkPersisted(t *testing.T) {
	exec := &stopWindowBaselineExec{}
	saver := &stubWorkInfoSaver{savedWorkId: 100}
	sess, h, cancel := newComboSession(300,
		runMode{workInfo: true, storeScope: storeScope{kind: scopeSelected, roles: []string{entity.StoreTypeImage}}},
		&fakeDupChecker{result: duplicate.DuplicateCheckResult{Class: duplicate.DuplicateMiss}},
		&fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}}, nil, saver, nil)
	defer cancel()
	exec.cancel = cancel
	sess.pluginExec = exec
	initialWorkId := sess.workId

	res := sess.runSectionCombo()

	if res != comboInterrupted {
		t.Fatalf("停止落于取流窗口应返回中断交控制面，实际 %d", res)
	}
	// 两阶段：取流阶段不得先取作品信息
	if len(exec.calls) != 1 || exec.calls[0] != "Start" {
		t.Fatalf("取流窗口只应调用 Start（CreateWorkInfo 应在全部轨道写满关流后），实际 %v", exec.calls)
	}
	if saver.calls != 0 || sess.workId != initialWorkId {
		t.Fatalf("停止窗口不得保存作品（calls=%d workId=%d），实际已保存", saver.calls, sess.workId)
	}
	if h.failed || h.skipped() {
		t.Fatalf("停止应经中断交控制面，不应失败或跳过收口（failed=%v skipped=%v）", h.failed, h.skipped())
	}
}

// newPostDownloadInfoSession 构造可完成单轨下载、在关流后调用 CreateWorkInfo 的混合模式
// 会话（真实暂存落盘 + 桩入库/事务依赖）。
func newPostDownloadInfoSession(t *testing.T, exec *fakePluginExec) (*execSession, *confirmHandle, context.CancelFunc, *stagingTestEnv, *stubWorkInfoSaver) {
	t.Helper()
	env := newStagingTestEnv(t)
	h, cancel := newConfirmHandle()
	wt := makeResumeWorkTask(1)
	saver := &stubWorkInfoSaver{savedWorkId: 100}
	deps := &Deps{
		WorkDirProvider:     stubWorkDirProvider{dir: env.workDir},
		SiteKeyResolver:     &fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}},
		DuplicateChecker:    &fakeDupChecker{result: duplicate.DuplicateCheckResult{Class: duplicate.DuplicateMiss}},
		WorkInfoSaver:       saver,
		StagingPaths:        stubStagingPaths{},
		StoreIngestor:       env.streamer,
		ResourceStoreWriter: env.assocWrite,
		ResourceRecomputer:  env.recompute,
		Transactor:          stubTransactor{ingestor: env.streamer},
		ResourceReader:      &stubResourceReader{resources: []*entity.Resource{}},
		ResourceSaver:       &stubResourceSaver{},
		ResourceUpdater:     &stubResourceSaver{},
	}
	sess := newExecSession(deps, h, wt)
	sess.mode = runMode{workInfo: true, storeScope: storeScope{kind: scopeSelected, roles: []string{entity.StoreTypeImage}}}
	sess.pluginExec = exec
	return sess, h, cancel, env, saver
}

// downloaedImageSpec 一轨可读完的 downloaded image spec
func downloadableImageSpec() *sdkdto.StoreSpec {
	return &sdkdto.StoreSpec{
		Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
		Continuable: new(true), ReadCloser: io.NopCloser(bytes.NewReader([]byte("abc"))),
	}
}

// TestCreateWorkInfoContractViolation_PluginError 同代（26）违规应答按插件错误收口：空应答、
// 空作品、缺身份、身份与任务不一致、缺作品名时均报插件错误；全部轨道已写满关流后才调用
// CreateWorkInfo，违规不保存作品、无正式资源/挂载写入。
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
			exec := &fakePluginExec{
				startSpecs:  []*sdkdto.StoreSpec{downloadableImageSpec()},
				workResp:    tc.workResp,
				workRespSet: true,
			}
			sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
			defer cancel()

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
			if len(exec.calls) != 2 || exec.calls[0] != "Start" || exec.calls[1] != "CreateWorkInfo" {
				t.Fatalf("目标态顺序应为 [Start CreateWorkInfo]（先取流写满关流再取信息），实际 %v", exec.calls)
			}
			if len(env.streamer.commits) != 0 {
				t.Fatalf("违规应答不得建正式资源行，实际 %d", len(env.streamer.commits))
			}
			if _, err := os.Stat(finalAbsPath(env, "image_000.png")); !os.IsNotExist(err) {
				t.Fatalf("违规应答不得有正式文件落位: %v", err)
			}
		})
	}
}
