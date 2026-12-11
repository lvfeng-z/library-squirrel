package extension

import (
	"context"
	"io"
	"testing"

	pluginsdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	transport "github.com/lvfeng-z/library-squirrel-sdk/transport"
	"google.golang.org/grpc"
)

// Create 流的 error 块语义：承载插件业务失败原因（用户可读文本），必为流的最后一块；
// gRPC 层错误（进程崩溃/连接中断/传输异常）不经 error 块、由 err 原样返回。
// 本文件以预置块序列的服务端流替身锚定代理侧的解析行为。

// fakeCreateStream 顺序吐出预置 CreateChunk 的服务端流替身；块耗尽后按 err 字段收尾
// （nil 为 io.EOF 正常结束，非 nil 模拟连接中断）。
type fakeCreateStream struct {
	grpc.ClientStream
	chunks []*gen.CreateChunk
	next   int
	err    error
}

func (s *fakeCreateStream) Recv() (*gen.CreateChunk, error) {
	if s.next >= len(s.chunks) {
		if s.err != nil {
			return nil, s.err
		}
		return nil, io.EOF
	}
	c := s.chunks[s.next]
	s.next++
	return c, nil
}

// fakeTaskClient 仅实现 Create 的任务服务客户端替身（其余方法经接口嵌入满足签名）。
type fakeTaskClient struct {
	gen.WorkFetchServiceClient
	stream *fakeCreateStream
}

func (c *fakeTaskClient) Create(context.Context, *gen.CreateRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[gen.CreateChunk], error) {
	return c.stream, nil
}

// fakeServiceAccessor 返回预置 GRPCPluginClient 的访问器替身。
type fakeServiceAccessor struct {
	client *transport.GRPCPluginClient
}

func (a *fakeServiceAccessor) GetServices(string) (*transport.GRPCPluginClient, bool) {
	if a.client == nil {
		return nil, false
	}
	return a.client, true
}

// newCreateProxy 构造以预置块序列为 Create 流的代理。
func newCreateProxy(chunks ...*gen.CreateChunk) *WorkFetchProxy {
	return NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{
		WorkFetch: &fakeTaskClient{stream: &fakeCreateStream{chunks: chunks}},
	}}, "", "")
}

// taskChunk 构造承载单个任务声明的块。
func taskChunk(siteWorkId string) *gen.CreateChunk {
	return &gen.CreateChunk{Payload: &gen.CreateChunk_Task{
		Task: &gen.TaskCreateResponse{TaskName: "t-" + siteWorkId, SiteWorkId: siteWorkId, Url: "http://x/" + siteWorkId},
	}}
}

// heartbeatChunk 构造心跳块（插件 Create handler 执行期等待保活的空消息）。
func heartbeatChunk() *gen.CreateChunk {
	return &gen.CreateChunk{Payload: &gen.CreateChunk_Heartbeat{Heartbeat: &gen.Heartbeat{}}}
}

// TestProxyCreate_FirstChunkError 插件 Create 错误返回时流仅含单个 error 块（无 mode 块）：
// 代理解析为零任务批量结果并承载 reason。
func TestProxyCreate_FirstChunkError(t *testing.T) {
	proxy := newCreateProxy(&gen.CreateChunk{Payload: &gen.CreateChunk_Error{Error: "获取令牌失败"}})

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if result.IsStream() {
		t.Fatal("期望批量模式，得到流式")
	}
	if got := len(result.Array()); got != 0 {
		t.Fatalf("期望零任务，得到 %d 个", got)
	}
	if got := result.Reason(); got != "获取令牌失败" {
		t.Fatalf("期望 reason 透传，得到 %q", got)
	}
}

// TestProxyCreate_BatchTrailingError 批量模式末尾 error 块承载插件声明的业务原因，任务照常收集。
func TestProxyCreate_BatchTrailingError(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: false}}},
		taskChunk("w-1"),
		&gen.CreateChunk{Payload: &gen.CreateChunk_Error{Error: "部分任务创建失败"}},
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if got := len(result.Array()); got != 1 {
		t.Fatalf("期望收集 1 个任务，得到 %d 个", got)
	}
	if got := result.Reason(); got != "部分任务创建失败" {
		t.Fatalf("期望 reason 透传，得到 %q", got)
	}
}

// TestProxyCreate_StreamTrailingError 流式模式末尾 error 块：任务照常流经 channel，
// reason 在 channel close 后可读（happens-before 由 close 建立）。
func TestProxyCreate_StreamTrailingError(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}},
		taskChunk("w-1"),
		&gen.CreateChunk{Payload: &gen.CreateChunk_Error{Error: "部分任务创建失败"}},
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式，得到批量")
	}
	var n int
	for item := range result.Items() {
		resp := item.Task()
		if resp == nil {
			t.Fatalf("期望 task 块条目，得到非 task 形态: %+v", item)
		}
		if resp.SiteWorkId != "w-1" {
			t.Fatalf("期望任务声明流经 channel，得到 SiteWorkId=%q", resp.SiteWorkId)
		}
		n++
	}
	if n != 1 {
		t.Fatalf("期望流经 1 个任务，得到 %d 个", n)
	}
	if got := result.Reason(); got != "部分任务创建失败" {
		t.Fatalf("期望流消费完毕后 reason 可读，得到 %q", got)
	}
}

// TestProxyCreate_BatchCleanEnd 批量模式无 error 块时以 io.EOF 正常收尾，reason 为空。
func TestProxyCreate_BatchCleanEnd(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: false}}},
		taskChunk("w-1"),
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if got := len(result.Array()); got != 1 {
		t.Fatalf("期望收集 1 个任务，得到 %d 个", got)
	}
	if got := result.Reason(); got != "" {
		t.Fatalf("无 error 块时 reason 应为空，得到 %q", got)
	}
}

// TestProxyCreate_RecvErrorReturned 批量模式收流途中 gRPC 层错误（非 io.EOF）：
// 原样返回错误，不吞成截断的批量结果。
func TestProxyCreate_RecvErrorReturned(t *testing.T) {
	client := &fakeTaskClient{stream: &fakeCreateStream{
		chunks: []*gen.CreateChunk{
			{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: false}}},
			taskChunk("w-1"),
		},
		err: io.ErrUnexpectedEOF,
	}}
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: client}}, "", "")

	if _, err := proxy.Create(context.Background(), "http://x"); err == nil {
		t.Fatal("gRPC 层收流错误应原样返回，得到 nil")
	}
}

// TestProxyCreate_HeartbeatBeforeMode 心跳块先于 mode 块到达（插件在 Create handler 内
// 等待用户输入等长逻辑时保活）：首块等待跳过心跳块，mode 块照常生效。
func TestProxyCreate_HeartbeatBeforeMode(t *testing.T) {
	proxy := newCreateProxy(
		heartbeatChunk(),
		heartbeatChunk(),
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: false}}},
		taskChunk("w-1"),
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if result.IsStream() {
		t.Fatal("期望批量模式，得到流式")
	}
	if got := len(result.Array()); got != 1 {
		t.Fatalf("期望收集 1 个任务，得到 %d 个", got)
	}
	if got := result.Reason(); got != "" {
		t.Fatalf("无 error 块时 reason 应为空，得到 %q", got)
	}
}

// TestProxyCreate_HeartbeatThenError 心跳块之后到达 error 块：等待期内插件以业务失败收口，
// reason 透传、零任务。
func TestProxyCreate_HeartbeatThenError(t *testing.T) {
	proxy := newCreateProxy(
		heartbeatChunk(),
		&gen.CreateChunk{Payload: &gen.CreateChunk_Error{Error: "等待期失败"}},
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if result.IsStream() {
		t.Fatal("期望批量模式，得到流式")
	}
	if got := len(result.Array()); got != 0 {
		t.Fatalf("期望零任务，得到 %d 个", got)
	}
	if got := result.Reason(); got != "等待期失败" {
		t.Fatalf("期望 reason 透传，得到 %q", got)
	}
}

// TestProxyCreate_BatchToleratesInterleavedHeartbeat 批量收集循环对心跳块零感知：
// 心跳穿插任务块之间不截断收集、不影响结果内容。
func TestProxyCreate_BatchToleratesInterleavedHeartbeat(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: false}}},
		taskChunk("w-1"),
		heartbeatChunk(),
		taskChunk("w-2"),
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if got := len(result.Array()); got != 2 {
		t.Fatalf("期望收集 2 个任务，得到 %d 个", got)
	}
}

// TestProxyCreate_StreamToleratesInterleavedHeartbeat 流式接收泵对心跳块零感知：
// 心跳穿插任务块之间不进结果 channel、不中断泵。
func TestProxyCreate_StreamToleratesInterleavedHeartbeat(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}},
		taskChunk("w-1"),
		heartbeatChunk(),
		taskChunk("w-2"),
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式，得到批量")
	}
	var ids []string
	for item := range result.Items() {
		resp := item.Task()
		if resp == nil {
			t.Fatalf("期望 task 块条目，得到非 task 形态: %+v", item)
		}
		ids = append(ids, resp.SiteWorkId)
	}
	if len(ids) != 2 || ids[0] != "w-1" || ids[1] != "w-2" {
		t.Fatalf("期望 2 个任务按序流经 channel，得到 %v", ids)
	}
}

// intentChunk 构造意图信号块（转入解析/已取消两态 + 文案）。
func intentChunk(kind gen.CreateIntentKind, message string) *gen.CreateChunk {
	return &gen.CreateChunk{Payload: &gen.CreateChunk_Intent{
		Intent: &gen.CreateIntent{Kind: kind, Message: message},
	}}
}

// TestProxyCreate_BatchTrailingIntent 批量模式末尾意图块：代理解析为零任务批量结果并承载
// 意图（kind 与文案透传），reason 保持空。
func TestProxyCreate_BatchTrailingIntent(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: false}}},
		intentChunk(gen.CreateIntentKind_CREATE_INTENT_KIND_TO_PARSE, "已转入解析工作台"),
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if result.IsStream() {
		t.Fatal("期望批量模式，得到流式")
	}
	if got := len(result.Array()); got != 0 {
		t.Fatalf("期望零任务，得到 %d 个", got)
	}
	if kind, msg := result.Intent(); kind != pluginsdkdto.CreateIntentToParse || msg != "已转入解析工作台" {
		t.Fatalf("期望意图 (ToParse, %q) 透传，得到 (%d, %q)", "已转入解析工作台", kind, msg)
	}
	if got := result.Reason(); got != "" {
		t.Fatalf("意图收尾不应携带 reason，得到 %q", got)
	}
}

// TestProxyCreate_StreamTrailingIntent 流式模式末尾意图块：channel 以零任务收尾关闭，
// 意图在 channel close 后可读（happens-before 由 close 建立）；已取消态经同一路径。
func TestProxyCreate_StreamTrailingIntent(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}},
		intentChunk(gen.CreateIntentKind_CREATE_INTENT_KIND_CANCELLED, "已取消本次导入"),
	)

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式，得到批量")
	}
	var n int
	for range result.Items() {
		n++
	}
	if n != 0 {
		t.Fatalf("期望零任务流经 channel，得到 %d 个", n)
	}
	if kind, msg := result.Intent(); kind != pluginsdkdto.CreateIntentCancelled || msg != "已取消本次导入" {
		t.Fatalf("期望意图 (Cancelled, %q) 在流消费完毕后可读，得到 (%d, %q)", "已取消本次导入", kind, msg)
	}
}

// TestProxyCreate_IntentKindInvalid 意图块 kind 非法（UNSPECIFIED/未知值，意图块只承载
// 两态）：按协议错误拒绝，不落成截断结果。
func TestProxyCreate_IntentKindInvalid(t *testing.T) {
	proxy := newCreateProxy(
		&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: false}}},
		intentChunk(gen.CreateIntentKind_CREATE_INTENT_KIND_UNSPECIFIED, "文案"),
	)

	if _, err := proxy.Create(context.Background(), "http://x"); err == nil {
		t.Fatal("非法意图 kind 应按协议错误返回，得到 nil")
	}
}
