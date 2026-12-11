package extension

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pluginsdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	pluginsdkliveness "github.com/lvfeng-z/library-squirrel-sdk/liveness"
	transport "github.com/lvfeng-z/library-squirrel-sdk/transport"
	"google.golang.org/grpc"
)

// 本文件是主程序→插件一问一答式调用的守卫用例（阶段3，验收3/验收4）：遍历四个插件侧
// 服务的全部一元方法——激活、关停（生命周期）、任务服务 6 个（生成作品信息、重试、暂停、
// 停止、查作品集原站顺序、查父集关系）、站点浏览器 2 个（打开、关闭）——逐个经代理或
// loader 抽出的函数调用「永不返回的假客户端」，断言传入插件的上下文都带截止时间：
// 插件挂死时调用方按时超时（此前激活与站点浏览器打开/关闭无时限）。主程序这一侧不挂
// 拦截器、沿用逐调用点写时限（自决2），本表对照 SDK liveness 集中表的类别三/类别四。
// 设置变更通知在另一个包，由既有用例覆盖（backend/plugin/plugin_setting_service_test.go
// 的 TestSettingChangeNotifyTimeoutDoesNotAffectSave）；流式方法（Create/Start/Resume/作者
// 拉取流）不经本表——判活归空闲窗（work_fetch_proxy_idle_test.go、site_author_fetcher_test.go）。
// 期限逐次读 SDK liveness 包级变量，本用例整体缩时注入（50ms）。

// deadlineProbe 记录假客户端收到的调用 ctx（供断言其带截止时间）
type deadlineProbe struct {
	mu  sync.Mutex
	ctx context.Context
}

func (p *deadlineProbe) record(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ctx = ctx
}

func (p *deadlineProbe) captured() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ctx
}

// hang 记录 ctx 后阻塞至其结束（「永不返回的假客户端」方法体，模拟插件 handler 挂死）
func hang(probe *deadlineProbe, ctx context.Context) error {
	probe.record(ctx)
	<-ctx.Done()
	return ctx.Err()
}

// hangingWorkFetchClient 任务服务 6 个一元方法全部挂死的客户端替身（流式方法经接口
// 嵌入满足签名，不经本表）
type hangingWorkFetchClient struct {
	gen.WorkFetchServiceClient
	probe *deadlineProbe
}

func (c *hangingWorkFetchClient) CreateWorkInfo(ctx context.Context, _ *gen.CreateWorkInfoRequest, _ ...grpc.CallOption) (*gen.WorkResponse, error) {
	return nil, hang(c.probe, ctx)
}

func (c *hangingWorkFetchClient) Retry(ctx context.Context, _ *gen.RetryRequest, _ ...grpc.CallOption) (*gen.WorkResponse, error) {
	return nil, hang(c.probe, ctx)
}

func (c *hangingWorkFetchClient) Pause(ctx context.Context, _ *gen.TaskResParamMessage, _ ...grpc.CallOption) (*gen.Empty, error) {
	return nil, hang(c.probe, ctx)
}

func (c *hangingWorkFetchClient) Stop(ctx context.Context, _ *gen.TaskResParamMessage, _ ...grpc.CallOption) (*gen.Empty, error) {
	return nil, hang(c.probe, ctx)
}

func (c *hangingWorkFetchClient) QueryWorkSetOrder(ctx context.Context, _ *gen.QueryWorkSetOrderRequest, _ ...grpc.CallOption) (*gen.QueryWorkSetOrderResponse, error) {
	return nil, hang(c.probe, ctx)
}

func (c *hangingWorkFetchClient) QueryWorkSetRelations(ctx context.Context, _ *gen.QueryWorkSetRelationsRequest, _ ...grpc.CallOption) (*gen.QueryWorkSetRelationsResponse, error) {
	return nil, hang(c.probe, ctx)
}

// hangingBrowserClient 站点浏览器打开/关闭挂死的客户端替身
type hangingBrowserClient struct {
	gen.SiteBrowserServiceClient
	probe *deadlineProbe
}

func (c *hangingBrowserClient) Open(ctx context.Context, _ *gen.BrowserRequest, _ ...grpc.CallOption) (*gen.Empty, error) {
	return nil, hang(c.probe, ctx)
}

func (c *hangingBrowserClient) Close(ctx context.Context, _ *gen.BrowserRequest, _ ...grpc.CallOption) (*gen.Empty, error) {
	return nil, hang(c.probe, ctx)
}

// hangingDeadlineLifecycleClient 激活/关停挂死的生命周期客户端替身（激活挂死超时专测
// 见 loader_activate_timeout_test.go）
type hangingDeadlineLifecycleClient struct {
	gen.PluginLifecycleClient
	probe *deadlineProbe
}

func (c *hangingDeadlineLifecycleClient) Activate(ctx context.Context, _ *gen.ActivateRequest, _ ...grpc.CallOption) (*gen.ActivateResponse, error) {
	return nil, hang(c.probe, ctx)
}

func (c *hangingDeadlineLifecycleClient) Shutdown(ctx context.Context, _ *gen.Empty, _ ...grpc.CallOption) (*gen.Empty, error) {
	return nil, hang(c.probe, ctx)
}

// TestHostToPluginUnaryCallsCarryDeadline 守卫主表：10 个一问一答式调用逐个经代理或
// 抽出的函数触达挂死的假客户端，断言（a）调用在期限内带 DeadlineExceeded 返回、
//（b）传给插件的上下文带截止时间。新增主程序→插件的一元调用不进本表（或表内调用点
// 漏套时限）即漏掉这道守卫
func TestHostToPluginUnaryCallsCarryDeadline(t *testing.T) {
	// 整体缩时：类别三/类别四期限逐次读取 SDK 包级变量，注入缩时值令挂死调用在用例期限内返回
	savedBusiness, savedBest := pluginsdkliveness.BusinessWaitTimeout, pluginsdkliveness.BestEffortTimeout
	pluginsdkliveness.BusinessWaitTimeout = 50 * time.Millisecond
	pluginsdkliveness.BestEffortTimeout = 50 * time.Millisecond
	defer func() {
		pluginsdkliveness.BusinessWaitTimeout = savedBusiness
		pluginsdkliveness.BestEffortTimeout = savedBest
	}()

	workFetchProbe := &deadlineProbe{}
	browserProbe := &deadlineProbe{}
	lifecycleProbe := &deadlineProbe{}
	accessor := &fakeServiceAccessor{client: &transport.GRPCPluginClient{
		Lifecycle: &hangingDeadlineLifecycleClient{probe: lifecycleProbe},
		WorkFetch: &hangingWorkFetchClient{probe: workFetchProbe},
		Browser:   &hangingBrowserClient{probe: browserProbe},
	}}
	proxy := NewWorkFetchProxy(accessor, "p-a", "ext")
	browserProxy := &SiteBrowserProxy{serviceAccessor: accessor, pluginPublicId: "p-a", extensionId: "ext"}

	cases := []struct {
		name   string
		invoke func() error
		probe  *deadlineProbe
	}{
		{"激活", func() error {
			return activatePlugin(accessor.client.Lifecycle, &gen.ActivateRequest{})
		}, lifecycleProbe},
		{"关停", func() error {
			return shutdownPlugin(accessor.client.Lifecycle)
		}, lifecycleProbe},
		{"生成作品信息", func() error {
			_, err := proxy.CreateWorkInfo(context.Background(), &pluginsdkdto.TaskDTO{})
			return err
		}, workFetchProbe},
		{"重试", func() error {
			_, err := proxy.Retry(context.Background(), &pluginsdkdto.TaskDTO{})
			return err
		}, workFetchProbe},
		{"暂停", func() error {
			return proxy.Pause(context.Background(), &pluginsdkdto.TaskResParam{})
		}, workFetchProbe},
		{"停止", func() error {
			return proxy.Stop(context.Background(), &pluginsdkdto.TaskResParam{})
		}, workFetchProbe},
		{"查作品集原站顺序", func() error {
			_, err := proxy.QueryWorkSetOrder(context.Background(), 1, "ws-1")
			return err
		}, workFetchProbe},
		{"查父集关系", func() error {
			_, err := proxy.QueryWorkSetRelations(context.Background(), 1, "ws-1")
			return err
		}, workFetchProbe},
		{"站点浏览器打开", func() error {
			return browserProxy.Open()
		}, browserProbe},
		{"站点浏览器关闭", func() error {
			return browserProxy.Close()
		}, browserProbe},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			err := tc.invoke()
			if err == nil {
				t.Fatal("插件挂死时应按时超时返回错误")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("期望超时错误（DeadlineExceeded），得到 %v", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("超时应在缩时期限内触发，实际耗时 %v", elapsed)
			}
			ctx := tc.probe.captured()
			if ctx == nil {
				t.Fatal("假客户端未收到调用（上下文未被记录）")
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Fatalf("经调用点传给插件的上下文应带截止时间，得到 %v", ctx)
			}
		})
	}
}
