package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/library-squirrel/backend/base"
	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/dto"
	entity2 "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/plugin"
	"github.com/library-squirrel/backend/task"
	"github.com/library-squirrel/backend/taskManager"
	"github.com/library-squirrel/backend/util"
)

// menuDeclForIcon 构造带 icon 的 menu 前端扩展声明（viewId 叶子项形态）
func menuDeclForIcon(t *testing.T, icon string) dto.FrontendExtensionDeclaration {
	t.Helper()
	content, err := json.Marshal(map[string]any{"viewId": "workbench", "icon": icon})
	if err != nil {
		t.Fatalf("构造 menu content 失败: %v", err)
	}
	return dto.FrontendExtensionDeclaration{ID: "workbench-menu", Name: "菜单", Kind: "menu", Content: content}
}

// viewDeclForKeepAlive 构造 view 前端扩展声明（code 内容类型，避免测试依赖静态资源解析）
func viewDeclForKeepAlive(t *testing.T, keepAlive bool) dto.FrontendExtensionDeclaration {
	t.Helper()
	content := map[string]any{"contentType": "code", "source": "export default {}"}
	if keepAlive {
		content["keepAlive"] = true
	}
	raw, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("构造 view content 失败: %v", err)
	}
	return dto.FrontendExtensionDeclaration{ID: "workbench-parse", Name: "解析", Kind: "view", Content: raw}
}

// TestParseFrontendExtensionViewKeepAlive view content.keepAlive 经解析填充到 FrontendExtensionConfig：
// 显式声明 true 时置位；未声明保持 false（旧清单零声明零变化）
func TestParseFrontendExtensionViewKeepAlive(t *testing.T) {
	declared := base.NewFrontendExtensionConfig()
	declared.Kind = base.FrontendExtensionKindView
	if err := parseFrontendExtensionContent(viewDeclForKeepAlive(t, true), declared, "com.lvfeng.localImport", "build1"); err != nil {
		t.Fatalf("解析 view content 失败: %v", err)
	}
	if !declared.KeepAlive {
		t.Fatalf("keepAlive=true 应填充到 cfg.KeepAlive，实际为 false")
	}

	absent := base.NewFrontendExtensionConfig()
	absent.Kind = base.FrontendExtensionKindView
	if err := parseFrontendExtensionContent(viewDeclForKeepAlive(t, false), absent, "com.lvfeng.localImport", "build1"); err != nil {
		t.Fatalf("解析 view content 失败: %v", err)
	}
	if absent.KeepAlive {
		t.Fatalf("未声明 keepAlive 时 cfg.KeepAlive 应为 false，实际为 true")
	}
}

// TestParseMenuContentHostIconRefPassthrough menu content.icon 的 ep: 宿主图标名引用须原样透传，
// 不拼接静态资源 URL（前端摄入层按名解析为 Element Plus 图标组件）
func TestParseMenuContentHostIconRefPassthrough(t *testing.T) {
	cfg := base.NewFrontendExtensionConfig()
	cfg.Kind = base.FrontendExtensionKindMenu
	if err := parseFrontendExtensionContent(menuDeclForIcon(t, "ep:MessageBox"), cfg, "com.lvfeng.localImport", "build1"); err != nil {
		t.Fatalf("解析 menu content 失败: %v", err)
	}
	if cfg.Icon != "ep:MessageBox" {
		t.Fatalf("ep: 名字引用应原样透传，得到 %q", cfg.Icon)
	}
}

// TestParseMenuContentIconPathResolvesToURL 图片相对路径仍解析为插件静态资源完整 URL（既有行为）
func TestParseMenuContentIconPathResolvesToURL(t *testing.T) {
	cfg := base.NewFrontendExtensionConfig()
	cfg.Kind = base.FrontendExtensionKindMenu
	if err := parseFrontendExtensionContent(menuDeclForIcon(t, "assets/icon.png"), cfg, "com.lvfeng.localImport", "build1"); err != nil {
		t.Fatalf("解析 menu content 失败: %v", err)
	}
	want := "/plugin/com.lvfeng.localImport/build1/assets/icon.png"
	if cfg.Icon != want {
		t.Fatalf("图片相对路径应解析为完整 URL %q，得到 %q", want, cfg.Icon)
	}
}

// TestParseMenuContentChildHostIconRefPassthrough 子菜单项的 ep: 名字引用同样透传（children 递归同路径）
func TestParseMenuContentChildHostIconRefPassthrough(t *testing.T) {
	childContentBytes, err := json.Marshal(map[string]any{"viewId": "child-view", "icon": "ep:MessageBox"})
	if err != nil {
		t.Fatalf("构造子项 content 失败: %v", err)
	}
	childContent := json.RawMessage(childContentBytes)
	parentContent, err := json.Marshal(map[string]any{
		"children": []map[string]any{{
			"id": "child-menu", "name": "子菜单", "kind": "menu", "content": childContent,
		}},
	})
	if err != nil {
		t.Fatalf("构造父项 content 失败: %v", err)
	}
	decl := dto.FrontendExtensionDeclaration{ID: "parent-menu", Name: "父菜单", Kind: "menu", Content: parentContent}
	cfg := base.NewFrontendExtensionConfig()
	cfg.Kind = base.FrontendExtensionKindMenu
	if err := parseFrontendExtensionContent(decl, cfg, "com.lvfeng.localImport", "build1"); err != nil {
		t.Fatalf("解析 menu content 失败: %v", err)
	}
	if len(cfg.Children) != 1 {
		t.Fatalf("应解析出 1 个子菜单项，得到 %d", len(cfg.Children))
	}
	if cfg.Children[0].Icon != "ep:MessageBox" {
		t.Fatalf("子项 ep: 名字引用应原样透传，得到 %q", cfg.Children[0].Icon)
	}
}

// —— 任务参与者集成用例（真实任务管理器 + 插件生命周期状态机 + app.go 装配的任务参与者）——
// 驱动插件停用链与任务管理的端到端交错：等待中任务计入停用检查、计数读库失败如实拒绝、
// 强制停用（取消信任）终止运行中与排队中的任务、停用完成后新发起的任务进入执行后失败。
// 停点推进用策略进入信号与有界状态轮询，不用 sleeps 猜时序。

// TestMain 测试环境挂 nop logger（生产 logger 由应用启动时 Init，测试中为 nil）；并把
// 用户数据目录指到进程级临时目录——插件清单读取与目录清理等落盘面与真实 %LOCALAPPDATA%
// 隔离。util.DataDir 首解即进程内固化，注入必须在任何测试触达前完成（故在 TestMain
// 而非各用例内设置）
func TestMain(m *testing.M) {
	if logger.Log == nil {
		logger.Log = zap.NewNop().Sugar()
	}
	dir, err := os.MkdirTemp("", "ls-app-test-datadir-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "建测试数据目录失败: %v\n", err)
		os.Exit(1)
	}
	os.Setenv(util.DataDirEnvVar, dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// participantPluginRow 构造已信任、已安装的插件记录（清单目录指向 rootPath）
func participantPluginRow(publicId, rootPath string) *entity2.Plugin {
	row := entity2.NewPlugin()
	row.PublicID = sql.NullString{String: publicId, Valid: true}
	row.Name = sql.NullString{String: "任务参与者插件", Valid: true}
	row.Version = sql.NullString{String: "1.0.0", Valid: true}
	row.Source = sql.NullString{String: plugin.SourceLocal, Valid: true}
	row.Uninstalled = sql.NullBool{Bool: false, Valid: true}
	row.Trusted = sql.NullBool{Bool: true, Valid: true}
	row.RootPath = sql.NullString{String: rootPath, Valid: true}
	return row
}

// writeParticipantManifest 在用户数据目录的 rootPath 下写最小插件清单（无扩展点——
// 激活视为成功且不进参与者相位，状态机进入运行中；清单目录随停用链清理）
func writeParticipantManifest(t *testing.T, rootPath string) {
	t.Helper()
	dataRoot, err := util.DataDir()
	if err != nil {
		t.Fatalf("解析测试数据目录失败: %v", err)
	}
	dir := filepath.Join(dataRoot, filepath.FromSlash(rootPath))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建插件清单目录失败: %v", err)
	}
	manifest := `{"id":"com.example.participant","name":"任务参与者插件","version":"1.0.0"}`
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("写插件清单失败: %v", err)
	}
}

// participantPluginRepo 插件记录仓储桩：GetByPublicId/Save/Updates 内存行表与写库计数
// （被拒的操作不得触达写库）；其余方法经嵌入的 nil 接口 panic（用例分支不应触达）
type participantPluginRepo struct {
	plugin.Repository
	byPublicId   map[string]*entity2.Plugin
	saveCalls    int
	updatesCalls int
}

func (r *participantPluginRepo) GetByPublicId(ctx context.Context, publicId string) (*entity2.Plugin, error) {
	return r.byPublicId[publicId], nil
}

func (r *participantPluginRepo) Save(ctx context.Context, p *entity2.Plugin) error {
	r.saveCalls++
	r.byPublicId[p.PublicID.String] = p
	return nil
}

func (r *participantPluginRepo) Updates(ctx context.Context, p *entity2.Plugin) error {
	r.updatesCalls++
	r.byPublicId[p.PublicID.String] = p
	return nil
}

// participantTaskRepo 任务核心行仓储桩：ListTaskTreeCore 按请求 id 过滤预置行；终态
// 落盘（BatchSetStatus）逐条记录——失败任务的原因文案经此断言（终态即时写库，无批量滞后）
type participantTaskRepo struct {
	mu       sync.Mutex
	rows     []*entity2.Task
	statuses map[int64]task.StatusUpdate
}

func (r *participantTaskRepo) ListTaskTreeCore(ctx context.Context, taskIds []int64, includeStatus ...task.TaskStatusEnum) ([]*entity2.Task, error) {
	want := make(map[int64]struct{}, len(taskIds))
	for _, id := range taskIds {
		want[id] = struct{}{}
	}
	out := make([]*entity2.Task, 0, len(taskIds))
	for _, row := range r.rows {
		if _, ok := want[row.GetID()]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r *participantTaskRepo) SetTaskTreeStatus(ctx context.Context, taskIds []int64, status task.TaskStatusEnum, includeStatus ...task.TaskStatusEnum) (int64, error) {
	return 0, nil
}

func (r *participantTaskRepo) BatchSetStatus(ctx context.Context, statuses map[int64]task.StatusUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, u := range statuses {
		r.statuses[id] = u
	}
	return nil
}

func (r *participantTaskRepo) ListBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) ([]*entity2.Task, error) {
	return nil, nil
}

// statusOf 取终态落盘记录（在场即任务已过终态即时写库）
func (r *participantTaskRepo) statusOf(id int64) (task.StatusUpdate, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.statuses[id]
	return u, ok
}

// participantProjector 作品任务领域行窄投影桩：按预置行表返回（插件身份在领域行，
// 按插件计数与终止经它圈定）；err 非 nil 时模拟读库失败
type participantProjector struct {
	rows map[int64]*entity2.WorkTask
	err  error
}

func (p *participantProjector) ListByIds(ctx context.Context, ids []int64) (map[int64]*entity2.WorkTask, error) {
	if p.err != nil {
		return nil, p.err
	}
	out := make(map[int64]*entity2.WorkTask, len(ids))
	for _, id := range ids {
		if wt, ok := p.rows[id]; ok {
			out[id] = wt
		}
	}
	return out, nil
}

// participantWorkTask 构造归属指定插件的领域行
func participantWorkTask(id int64, pluginPublicId string) *entity2.WorkTask {
	wt := entity2.NewWorkTask(id)
	wt.PluginPublicID = sql.NullString{String: pluginPublicId, Valid: true}
	return wt
}

// participantTaskRow 构造插件任务核心行（Created、根级独立单元，taskType 绑定执行面策略）
func participantTaskRow(id int64, taskType string) *entity2.Task {
	row := entity2.NewTask()
	row.SetID(id)
	row.TaskType = sql.NullString{String: taskType, Valid: true}
	row.TaskName = sql.NullString{String: "插件任务样例", Valid: true}
	row.Status = int(taskManager.TaskStateCreated)
	return row
}

// blockingParticipantStrategy 占并发名额的执行面策略桩：进入执行发信号并阻塞至
// RunCtx 取消（停止命令的中断信号）。不实现中断通知——跳过插件停止通知的语义已在
// taskManager 包按插件终止用例锚定
type blockingParticipantStrategy struct {
	entered chan struct{}
}

func newBlockingParticipantStrategy() *blockingParticipantStrategy {
	return &blockingParticipantStrategy{entered: make(chan struct{}, 1)}
}

func (s *blockingParticipantStrategy) Execute(h taskManager.StrategyHandle) {
	s.entered <- struct{}{}
	<-h.RunCtx().Done()
}

// absentPluginStrategy 停用后新开始的任务的执行面策略：执行内向插件服务查生命周期
// 状态，非运行中即以失败收口——等价生产链路（向插件发起调用时取不到进程而失败）；
// 自报终态即返回，无外部命令收口依赖（不悬挂）
type absentPluginStrategy struct {
	svc      *plugin.Service
	publicId string
}

func (s *absentPluginStrategy) Execute(h taskManager.StrategyHandle) {
	status, err := s.svc.GetPluginStatus(context.Background(), s.publicId)
	if err != nil || status.LifecycleState != "active" {
		h.Fail("插件未运行，任务执行失败")
		return
	}
	<-h.RunCtx().Done()
}

// waitTaskState 有界轮询等待任务到达指定状态（内存命中路径；超时即失败——「不悬挂」
// 类断言经此约束）
func waitTaskState(t *testing.T, mgr *taskManager.Manager, taskId int64, want taskManager.TaskState, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st, err := mgr.GetTaskState(taskId); err == nil && st == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, err := mgr.GetTaskState(taskId)
	t.Fatalf("等待任务 %d 进入 %v 超时（当前 %d, %v）", taskId, want, st, err)
}

// waitTaskFailed 有界轮询等待任务以失败终态落盘并返回落盘记录（终态即时写库先于内存
// 清理，任务从内存消失后 GetTaskState 不再可见——落盘记录是失败终态的稳定观测点）
func waitTaskFailed(t *testing.T, repo *participantTaskRepo, taskId int64, timeout time.Duration) task.StatusUpdate {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if u, ok := repo.statusOf(taskId); ok && u.Status == task.TaskStatusFailed {
			return u
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待任务 %d 失败终态超时", taskId)
	return task.StatusUpdate{}
}

// shutdownParticipantManager 优雅关闭收口：暂停/取消残余任务并停刷盘协程（程序关停的
// 公共入口，内部关闭通道由其收口）
func shutdownParticipantManager(t *testing.T, mgr *taskManager.Manager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.GracefulShutdown(ctx); err != nil {
		t.Fatalf("收口任务管理器失败: %v", err)
	}
}

// newParticipantService 装配带任务参与者的真实插件服务（记录行 + 清单目录 + 只注册
// 任务域参与者——停用链的其余参与者与本组用例无关）并激活插件至运行中
func newParticipantService(t *testing.T, publicId, rootPath string, mgr *taskManager.Manager) (*plugin.Service, *participantPluginRepo) {
	t.Helper()
	writeParticipantManifest(t, rootPath)
	row := participantPluginRow(publicId, rootPath)
	repo := &participantPluginRepo{byPublicId: map[string]*entity2.Plugin{publicId: row}}
	// 备份提供者不在停用链触达面内（重装/卸载的备份解析与清理分支不进入本组用例）
	svc := plugin.NewService(repo, nil)
	svc.RegisterLifecycleParticipant(&taskManagerParticipant{mgr: mgr})
	if err := svc.ActivatePlugin(context.Background(), row); err != nil {
		t.Fatalf("激活插件失败: %v", err)
	}
	return svc, repo
}

// TestTaskManagerParticipant_WaitingTaskBlocksStop 有等待中任务时停用被拦：运行中加
// 排队中（升级与修复共用的非强制停用链，操作类型 PluginStopOpUpdate）大于零即否决，
// 提示含两数合计；插件保持运行中且写库未被触达
func TestTaskManagerParticipant_WaitingTaskBlocksStop(t *testing.T) {
	const publicId = "com.example.participant.waiting"
	ctx := context.Background()
	mgr := taskManager.NewManager(1,
		&participantTaskRepo{rows: []*entity2.Task{participantTaskRow(1, "block1"), participantTaskRow(2, "block2")}, statuses: map[int64]task.StatusUpdate{}},
		taskManager.NewNoopEventPusher(),
		&taskManager.TaskDeps{Pusher: taskManager.NewNoopEventPusher()},
		map[string]taskManager.ExecutionStrategy{"block1": newBlockingParticipantStrategy(), "block2": newBlockingParticipantStrategy()},
		&participantProjector{rows: map[int64]*entity2.WorkTask{1: participantWorkTask(1, publicId), 2: participantWorkTask(2, publicId)}},
		nil)
	defer shutdownParticipantManager(t, mgr)

	// 任务 1 独占并发名额进入处理中，任务 2 排队等待
	if err := mgr.StartTaskTrees(ctx, []int64{1}); err != nil {
		t.Fatalf("启动任务 1 失败: %v", err)
	}
	waitTaskState(t, mgr, 1, taskManager.TaskStateProcessing, 3*time.Second)
	if err := mgr.StartTaskTrees(ctx, []int64{2}); err != nil {
		t.Fatalf("启动任务 2 失败: %v", err)
	}
	waitTaskState(t, mgr, 2, taskManager.TaskStateWaiting, 3*time.Second)

	svc, repo := newParticipantService(t, publicId, "plugin/participant/waiting", mgr)
	participant := &taskManagerParticipant{mgr: mgr}

	// 升级形态的停用前检查（操作类型 PluginStopOpUpdate）：运行中 1 + 排队中 1 即拦
	err := participant.PrepareStop(ctx, publicId, plugin.PluginStopOpUpdate, false)
	if err == nil || !strings.Contains(err.Error(), "该插件有 2 个任务正在运行或排队，请先暂停或等待其完成后再操作") {
		t.Fatalf("等待中任务应计入停用检查, 得到 %v", err)
	}

	// 经重装入口的全链路形态：否决直达调用方，插件保持运行中、写库未被触达
	_, _, err = svc.ReinstallFromPath(ctx, publicId, "package.zip")
	if err == nil || !strings.Contains(err.Error(), "该插件有 2 个任务正在运行或排队，请先暂停或等待其完成后再操作") {
		t.Fatalf("重装链停用应被任务否决, 得到 %v", err)
	}
	if repo.saveCalls != 0 || repo.updatesCalls != 0 {
		t.Fatalf("被拒的重装不应触达写库, save=%d updates=%d", repo.saveCalls, repo.updatesCalls)
	}
	status, err2 := svc.GetPluginStatus(ctx, publicId)
	if err2 != nil || status.LifecycleState != "active" {
		t.Fatalf("否决后插件应保持运行中, 得到 (%v, %v)", status, err2)
	}
	if st, err3 := mgr.GetTaskState(1); err3 != nil || st != taskManager.TaskStateProcessing {
		t.Fatalf("否决后任务 1 应仍在处理中, 得到 (%d, %v)", st, err3)
	}
}

// TestTaskManagerParticipant_CountUnknownRejectsStop 计数读库失败时停用被拒：拿不到
// 如实数字按错误否决（哨兵可判定、文案如实），不按零放行
func TestTaskManagerParticipant_CountUnknownRejectsStop(t *testing.T) {
	const publicId = "com.example.participant.unknown"
	ctx := context.Background()
	mgr := taskManager.NewManager(1,
		&participantTaskRepo{rows: []*entity2.Task{participantTaskRow(1, "block1")}, statuses: map[int64]task.StatusUpdate{}},
		taskManager.NewNoopEventPusher(),
		&taskManager.TaskDeps{Pusher: taskManager.NewNoopEventPusher()},
		map[string]taskManager.ExecutionStrategy{"block1": newBlockingParticipantStrategy()},
		&participantProjector{err: errors.New("数据库不可用")},
		nil)
	defer shutdownParticipantManager(t, mgr)

	if err := mgr.StartTaskTrees(ctx, []int64{1}); err != nil {
		t.Fatalf("启动任务 1 失败: %v", err)
	}
	waitTaskState(t, mgr, 1, taskManager.TaskStateProcessing, 3*time.Second)

	svc, repo := newParticipantService(t, publicId, "plugin/participant/unknown", mgr)

	_, _, err := svc.ReinstallFromPath(ctx, publicId, "package.zip")
	if err == nil {
		t.Fatal("计数读库失败时停用应被拒绝")
	}
	if !strings.Contains(err.Error(), "无法确认该插件的任务状态，请稍后重试") {
		t.Fatalf("拒绝文案应为任务状态未知提示, 得到 %q", err.Error())
	}
	if !errors.Is(err, taskManager.ErrPluginTaskStateUnknown) {
		t.Fatalf("应可判定为任务状态未知哨兵错误, 得到 %v", err)
	}
	if repo.saveCalls != 0 || repo.updatesCalls != 0 {
		t.Fatalf("被拒的重装不应触达写库, save=%d updates=%d", repo.saveCalls, repo.updatesCalls)
	}
	status, err2 := svc.GetPluginStatus(ctx, publicId)
	if err2 != nil || status.LifecycleState != "active" {
		t.Fatalf("拒绝后插件应保持运行中, 得到 (%v, %v)", status, err2)
	}
	if st, err3 := mgr.GetTaskState(1); err3 != nil || st != taskManager.TaskStateProcessing {
		t.Fatalf("拒绝后任务 1 应仍在处理中, 得到 (%d, %v)", st, err3)
	}
}

// TestTaskManagerParticipant_UntrustFailsRunningAndWaitingTasks 取消信任（强制停用）：
// 强制停用钩子终止该插件运行中与排队中的任务，失败原因为「所属插件已取消信任」；
// 被终止的等待中任务不再被并发名额释放唤醒（名额转给队首的别的插件任务）；信任标记
// 落库发生在停用成功之后
func TestTaskManagerParticipant_UntrustFailsRunningAndWaitingTasks(t *testing.T) {
	const publicId = "com.example.participant.untrust"
	const otherPlugin = "com.example.other"
	ctx := context.Background()
	strat1, strat2, strat3 := newBlockingParticipantStrategy(), newBlockingParticipantStrategy(), newBlockingParticipantStrategy()
	taskRepo := &participantTaskRepo{rows: []*entity2.Task{participantTaskRow(1, "block1"), participantTaskRow(2, "block2"), participantTaskRow(3, "block3")}, statuses: map[int64]task.StatusUpdate{}}
	mgr := taskManager.NewManager(1,
		taskRepo,
		taskManager.NewNoopEventPusher(),
		&taskManager.TaskDeps{Pusher: taskManager.NewNoopEventPusher()},
		map[string]taskManager.ExecutionStrategy{"block1": strat1, "block2": strat2, "block3": strat3},
		&participantProjector{rows: map[int64]*entity2.WorkTask{1: participantWorkTask(1, publicId), 2: participantWorkTask(2, publicId), 3: participantWorkTask(3, otherPlugin)}},
		nil)
	defer shutdownParticipantManager(t, mgr)

	if err := mgr.StartTaskTrees(ctx, []int64{1}); err != nil {
		t.Fatalf("启动任务 1 失败: %v", err)
	}
	waitTaskState(t, mgr, 1, taskManager.TaskStateProcessing, 3*time.Second)
	for _, id := range []int64{2, 3} {
		if err := mgr.StartTaskTrees(ctx, []int64{id}); err != nil {
			t.Fatalf("启动任务 %d 失败: %v", id, err)
		}
		waitTaskState(t, mgr, id, taskManager.TaskStateWaiting, 3*time.Second)
	}

	svc, repo := newParticipantService(t, publicId, "plugin/participant/untrust", mgr)

	// 强制取消信任：停用成功（含钩子终止）后信任标记才落库
	pluginRow, _, err := svc.SetTrusted(ctx, publicId, false, true)
	if err != nil {
		t.Fatalf("强制取消信任失败: %v", err)
	}
	if repo.saveCalls != 1 {
		t.Fatalf("信任标记应在停用成功后落库一次, 实际 %d 次", repo.saveCalls)
	}
	if row := repo.byPublicId[publicId]; row == nil || !row.Trusted.Valid || row.Trusted.Bool {
		t.Fatalf("取消信任后记录应为未信任, 得到 %+v", row.Trusted)
	}
	if pluginRow.Trusted.Valid && pluginRow.Trusted.Bool {
		t.Fatal("返回的插件实体应为未信任")
	}

	// 任务 1（处理中）以取消信任原因失败
	if u := waitTaskFailed(t, taskRepo, 1, 3*time.Second); u.ErrorMessage.String != "所属插件已取消信任" {
		t.Fatalf("任务 1 失败原因应为取消信任文案, 得到 %q", u.ErrorMessage.String)
	}

	// 任务 2（等待中）失败且从未进入执行——之后释放的名额不再唤醒它
	if u := waitTaskFailed(t, taskRepo, 2, 3*time.Second); u.ErrorMessage.String != "所属插件已取消信任" {
		t.Fatalf("任务 2 失败原因应为取消信任文案, 得到 %q", u.ErrorMessage.String)
	}
	select {
	case <-strat2.entered:
		t.Fatal("已终止的等待中任务不应被唤醒执行")
	default:
	}

	// 任务 3（别的插件，队首）：任务 1 释放的名额照常唤醒它——名额释放后不再流向已
	// 移出队列的任务 2
	waitTaskState(t, mgr, 3, taskManager.TaskStateProcessing, 3*time.Second)
	select {
	case <-strat3.entered:
	default:
		t.Fatal("别的插件任务应被释放的名额唤醒")
	}
}

// TestTaskManagerParticipant_StartAfterStopFailsInExecution 停用检查通过（无运行中与
// 排队中任务）后停用完成，此时新发起的开始（任务页手动与外部接口共用 StartTaskTrees
// 入口）进入执行后取不到插件而失败，不悬挂
func TestTaskManagerParticipant_StartAfterStopFailsInExecution(t *testing.T) {
	const publicId = "com.example.participant.afterstop"
	ctx := context.Background()
	taskRepo := &participantTaskRepo{rows: []*entity2.Task{participantTaskRow(1, "afterstop")}, statuses: map[int64]task.StatusUpdate{}}
	postStop := &absentPluginStrategy{publicId: publicId}
	mgr := taskManager.NewManager(1,
		taskRepo,
		taskManager.NewNoopEventPusher(),
		&taskManager.TaskDeps{Pusher: taskManager.NewNoopEventPusher()},
		map[string]taskManager.ExecutionStrategy{"afterstop": postStop},
		&participantProjector{rows: map[int64]*entity2.WorkTask{1: participantWorkTask(1, publicId)}},
		nil)
	defer shutdownParticipantManager(t, mgr)

	svc, _ := newParticipantService(t, publicId, "plugin/participant/afterstop", mgr)
	postStop.svc = svc

	// 无该插件任务：停用前检查通过，停用完成（重装在停用之后因安装包不可用失败，
	// 与任务侧语义无关）
	_, _, err := svc.ReinstallFromPath(ctx, publicId, "不存在安装包.zip")
	if err == nil || strings.Contains(err.Error(), "任务正在运行或排队") || strings.Contains(err.Error(), "无法确认") {
		t.Fatalf("停用检查应通过（无任务）, 得到 %v", err)
	}
	status, err2 := svc.GetPluginStatus(ctx, publicId)
	if err2 != nil || status.LifecycleState != "inactive" {
		t.Fatalf("停用后插件应为未激活, 得到 (%v, %v)", status, err2)
	}

	// 新发起的开始：进入执行后在插件调用步失败（3 秒上界内到达失败终态，不悬挂）
	if err := mgr.StartTaskTrees(ctx, []int64{1}); err != nil {
		t.Fatalf("启动任务 1 失败: %v", err)
	}
	if u := waitTaskFailed(t, taskRepo, 1, 3*time.Second); u.ErrorMessage.String == "" {
		t.Fatal("任务 1 应带失败原因进入终态")
	}
	if !mgr.IsIdle() {
		t.Fatal("任务收口后管理器应空闲")
	}
}
