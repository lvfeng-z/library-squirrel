package extension

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	pluginsdkliveness "github.com/lvfeng-z/library-squirrel-sdk/liveness"
	"google.golang.org/grpc"
)

// 本文件锚定「插件激活挂死，调用方按时超时」（阶段3 三个漏网点之一）：激活原无时限——
// 「插件」页的信任/安装/修复与程序启动的串行装载序列都会被卡死的插件初始化拖住。
// activatePlugin 以生命周期客户端为入参收拢调用（便于本文件替换假客户端），期限经
// liveness 类别三（有业务等待）BusinessWaitTimeout 逐次读取包级变量——用例整体缩时注入。

// hangingActivateClient Activate 永不返回的客户端替身（模拟插件初始化挂死）：阻塞至
// 调用 ctx 结束
type hangingActivateClient struct {
	gen.PluginLifecycleClient
}

func (c *hangingActivateClient) Activate(ctx context.Context, _ *gen.ActivateRequest, _ ...grpc.CallOption) (*gen.ActivateResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// failingActivateClient Activate 立即报错的客户端替身（插件自行失败，未到期限）
type failingActivateClient struct {
	gen.PluginLifecycleClient
	err error
}

func (c *failingActivateClient) Activate(context.Context, *gen.ActivateRequest, ...grpc.CallOption) (*gen.ActivateResponse, error) {
	return nil, c.err
}

// TestActivatePlugin_HangTimesOut 插件 Activate 挂死：BusinessWaitTimeout（缩时注入 50ms）
// 期限内返回失败并携带中文超时原因（超时走既有失败分支，由 LoadPluginProcess 终止插件
// 进程并返回加载失败——「插件」页降级提示与启动期状态面板可见）。
func TestActivatePlugin_HangTimesOut(t *testing.T) {
	saved := pluginsdkliveness.BusinessWaitTimeout
	pluginsdkliveness.BusinessWaitTimeout = 50 * time.Millisecond
	defer func() { pluginsdkliveness.BusinessWaitTimeout = saved }()

	start := time.Now()
	err := activatePlugin(&hangingActivateClient{}, &gen.ActivateRequest{})
	if err == nil {
		t.Fatal("插件激活挂死时应按时超时返回错误")
	}
	if !errors.Is(err, ErrPluginActivateTimeout) {
		t.Fatalf("期望激活超时哨兵错误（ErrPluginActivateTimeout），得到 %v", err)
	}
	if !strings.Contains(err.Error(), "插件激活超时（30 秒内未完成初始化），插件进程已终止") {
		t.Fatalf("超时错误应携带中文超时原因，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时应在缩时期限内触发，实际耗时 %v", elapsed)
	}
}

// TestActivatePlugin_PluginErrorPassesThrough 插件自行报错（未到期限）：错误原样透传，
// 不误标为超时——挂死检测只认「期限届满而插件未回话」
func TestActivatePlugin_PluginErrorPassesThrough(t *testing.T) {
	client := &failingActivateClient{err: errors.New("插件初始化失败")}
	err := activatePlugin(client, &gen.ActivateRequest{})
	if !errors.Is(err, client.err) {
		t.Fatalf("插件自身错误应原样透传，得到 %v", err)
	}
}
