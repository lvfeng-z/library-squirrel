package task

import (
	"context"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model/entity"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// TestCreateTaskByURL_StreamConsumerReturnsOnCtxCancel 流式创建中调用方 ctx 取消：
// 消费循环退出、CreateTaskByURL 返回，不因插件流持续产出而永久等待
// （消费侧逐项检查 ctx.Done 的保持性锚定——插件侧泵的对应退出行为由 extension 包用例锚定）。
func TestCreateTaskByURL_StreamConsumerReturnsOnCtxCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 生产者随 ctx 取消退出并关闭流 channel（与代理接收泵的收尾契约一致：泵退出即 close）；
	// 取消前持续产出任务声明
	taskChan := make(chan *sdkdto.TaskCreateResponse)
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer close(taskChan)
		for {
			select {
			case taskChan <- &sdkdto.TaskCreateResponse{
				TaskName:     "t",
				SiteWorkId:   "w",
				Url:          "http://x",
				SiteKey:      testSiteKey,
				ResourceType: entity.ResourceTypeImage,
			}:
			case <-ctx.Done():
				return
			}
		}
	}()

	handler := &fakePluginWorkFetcher{create: func(_ context.Context, _ string) (*sdkdto.TaskCreateResult, error) {
		return sdkdto.StreamResult(taskChan), nil
	}}
	svc, _ := newCreateByURLService(t,
		&fakeWorkFetchGetter{handlers: map[string]sdkdto.WorkFetcher{"pub-a/ext-a": handler}},
		newURLListenerService(namedListener("pub-a", "插件A", "ext-a")))

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		svc.CreateTaskByURL(ctx, "http://x/1")
	}()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("调用方取消后 CreateTaskByURL 未返回（消费侧取消检查失效）")
	}

	select {
	case <-producerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("生产者应随 ctx 取消退出")
	}
}

// ctxAwareStreamHandler 处理器替身：Create 以收到的调用 ctx 驱动流生产——ctx 取消即
// 停发并收流（与代理接收泵的收尾契约一致）。receivedCtx 记录调用传入的上下文，供断言
// 调用方 ctx 经接口方法直达处理器。
type ctxAwareStreamHandler struct {
	sdkdto.WorkFetcher
	receivedCtx context.Context
}

func (f *ctxAwareStreamHandler) Create(ctx context.Context, url string) (*sdkdto.TaskCreateResult, error) {
	f.receivedCtx = ctx
	ch := make(chan *sdkdto.TaskCreateResponse)
	go func() {
		defer close(ch)
		for {
			select {
			case ch <- &sdkdto.TaskCreateResponse{
				TaskName:     "t",
				SiteWorkId:   "w",
				Url:          "http://x",
				SiteKey:      testSiteKey,
				ResourceType: entity.ResourceTypeImage,
			}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return sdkdto.StreamResult(ch), nil
}

// TestCreateTaskByURL_PassesCallerCtxToCreate 生产通道接线锚定：CreateTaskByURL 经接口
// 方法 Create(ctx, url)（契约 24 起带 ctx 首参）把调用方 ctx 直达插件处理器——取消后
// 生产随 ctx 终止、消费终止、调用返回，且处理器收到的就是被取消的调用方 ctx。
func TestCreateTaskByURL_PassesCallerCtxToCreate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	handler := &ctxAwareStreamHandler{}
	svc, _ := newCreateByURLService(t,
		&fakeWorkFetchGetter{handlers: map[string]sdkdto.WorkFetcher{"pub-a/ext-a": handler}},
		newURLListenerService(namedListener("pub-a", "插件A", "ext-a")))

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		svc.CreateTaskByURL(ctx, "http://x/1")
	}()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("调用方取消后 CreateTaskByURL 未返回（ctx 未随接口方法接线或取消未传播）")
	}
	if handler.receivedCtx == nil {
		t.Fatal("处理器未收到 Create 调用（上下文未被记录）")
	}
	if err := handler.receivedCtx.Err(); err != context.Canceled {
		t.Fatalf("处理器收到的上下文应随调用方取消而取消，得到 %v", err)
	}
}

// TestStreamCancelledIntentMarksTreePendingCleanupWhenCleanupBlocked 流取消意图 + 清理失败
// 注入（DELETE 全拒触发器）：放弃登记成功而整树清理失败 → 树行保留且父行创建状态=待清理
// ——执行入口与手动删除均被该状态拒绝，树持续不可执行；错误项按待确认透出（结果待确认，
// 树行留待后续处置接手）。
func TestStreamCancelledIntentMarksTreePendingCleanupWhenCleanupBlocked(t *testing.T) {
	svc, db := newRealDBStreamService(t)
	if err := db.Exec(`CREATE TRIGGER reject_task_delete BEFORE DELETE ON task BEGIN SELECT RAISE(ABORT,'cleanup-blocked'); END`).Error; err != nil {
		t.Fatalf("建清理阻断触发器失败: %v", err)
	}
	in := make(chan *sdkdto.CreateStreamItem, 1)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-1"), childOf("inline-2", "c-2")))
	close(in)

	out, err := svc.handleCreateTaskStreamWithOutcome(context.Background(), in, testListener(), createStreamFlushBatchSize,
		&stubStreamOutcome{kind: sdkdto.CreateIntentCancelled})
	if err != nil {
		t.Fatalf("handleCreateTaskStreamWithOutcome 返回错误: %v", err)
	}
	var unknown int
	var errs []error
	for item := range out {
		if item.Error != nil {
			errs = append(errs, item.Error)
			if item.Unknown {
				unknown++
			}
		}
	}
	if len(errs) != 1 || unknown != 1 {
		t.Fatalf("期望恰 1 个待确认错误项（清理失败），得到 errs=%v unknown=%d", errs, unknown)
	}
	var creationStatus int64
	if err := db.Raw(`SELECT creation_status FROM task WHERE task_name = 'work-X'`).Scan(&creationStatus).Error; err != nil {
		t.Fatalf("查父行创建状态失败: %v", err)
	}
	if creationStatus != int64(entity.TaskCreationPendingCleanup) {
		t.Fatalf("放弃树父行创建状态应为待清理 %d，得到 %d", entity.TaskCreationPendingCleanup, creationStatus)
	}
	assertTableCount(t, db, "task", 3)
}
