package extension

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	pluginsdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	transport "github.com/lvfeng-z/library-squirrel-sdk/transport"
	"google.golang.org/grpc"
)

// 本文件锚定流式链路的空闲超时与取消语义：
// - 单次接收等待数据的窗口为「两次数据之间的最大空闲」，到期 cancel 所属流 ctx（插件 hang → 超时错误）
// - Create 接收泵在流 ctx 取消后退出（结果 channel 关闭），不再因消费方停止读取而永久阻塞
// - 泵循环首块之后同样受空闲窗约束：数据停发（插件死亡/读挂起）到期收流报错，心跳块豁免
// - 首个实质块（task/children_batch）到达前接收窗按 preFirstItemIdleWindowFactor 放宽（冷首域
//   核对相位无心跳可喂窗），首个实质块后回落基窗；扩窗仍为有界上限（挂死检测保留）
// - unary 调用以调用方 ctx 为基：调用方取消立即打断 gRPC 等待
// 超时窗口经 readerIdleTimeout 覆写注入缩时值（生产默认 60s 语义以「缩时内报错」等价验证）

// hangingTaskClient 建流即成功的客户端替身：流的 Recv 永久阻塞直至流 ctx 取消
// （模拟插件 hang：连接活但不产出数据）。
type hangingTaskClient struct {
	gen.WorkFetchServiceClient
}

func (c *hangingTaskClient) Create(ctx context.Context, _ *gen.CreateRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[gen.CreateChunk], error) {
	return &ctxBlockCreateStream{streamCtx: ctx}, nil
}

// ctxBlockCreateStream Recv 阻塞至流 ctx 取消的流替身
type ctxBlockCreateStream struct {
	grpc.ClientStream
	streamCtx context.Context
}

func (s *ctxBlockCreateStream) Recv() (*gen.CreateChunk, error) {
	<-s.streamCtx.Done()
	return nil, s.streamCtx.Err()
}

// endlessTaskClient 建流即成功的客户端替身：首块声明流式模式，之后无限产出任务块直至流 ctx 取消
// （模拟插件持续产出、消费方停止读取的泄漏场景）。
type endlessTaskClient struct {
	gen.WorkFetchServiceClient
}

func (c *endlessTaskClient) Create(ctx context.Context, _ *gen.CreateRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[gen.CreateChunk], error) {
	return &endlessCreateStream{streamCtx: ctx, first: true}, nil
}

type endlessCreateStream struct {
	grpc.ClientStream
	streamCtx context.Context
	first     bool
}

func (s *endlessCreateStream) Recv() (*gen.CreateChunk, error) {
	if s.first {
		s.first = false
		return &gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}}, nil
	}
	select {
	case <-s.streamCtx.Done():
		return nil, s.streamCtx.Err()
	default:
		return taskChunk("w-endless"), nil
	}
}

// blockingPauseClient Pause 调用阻塞直至 ctx 取消的客户端替身（模拟插件 handler 卡死）
type blockingPauseClient struct {
	gen.WorkFetchServiceClient
}

func (c *blockingPauseClient) Pause(ctx context.Context, _ *gen.TaskResParamMessage, _ ...grpc.CallOption) (*gen.Empty, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestProxyCreate_FirstChunkIdleTimeout 插件建流后不产出（hang）：首块接收在空闲窗口内到期，
// 返回超时错误而非无限阻塞。
func TestProxyCreate_FirstChunkIdleTimeout(t *testing.T) {
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &hangingTaskClient{}}}, "", "")
	proxy.readerIdleTimeout = 40 * time.Millisecond

	start := time.Now()
	_, err := proxy.Create(context.Background(), "http://x")
	if err == nil {
		t.Fatal("插件 hang 时 Create 应返回超时错误")
	}
	if !strings.Contains(err.Error(), "空闲超时") {
		t.Fatalf("期望空闲超时错误，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时应在缩时窗口内触发，实际耗时 %v", elapsed)
	}
}

// TestProxyCreateStream_PumpExitsOnCallerCancel 流式模式消费方停止读取（channel 缓冲占满）后：
// 调用方取消流 ctx，接收泵应退出并关闭结果 channel，不再永久阻塞在发送上。
func TestProxyCreateStream_PumpExitsOnCallerCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &endlessTaskClient{}}}, "", "")

	result, err := proxy.Create(ctx, "http://x")
	if err != nil {
		t.Fatalf("createStream 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式")
	}

	// 不消费结果 channel：泵填满缓冲后阻塞在发送上
	time.Sleep(50 * time.Millisecond)
	cancel()

	drained := make(chan int)
	go func() {
		n := 0
		for range result.Items() {
			n++
		}
		drained <- n
	}()
	select {
	case n := <-drained:
		if n < 16 {
			t.Fatalf("泵应已填满 16 项缓冲后进入发送阻塞，实际仅产出 %d 项", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("调用方取消后泵未退出（结果 channel 未关闭）")
	}
}

// TestProxyPause_CallerCancelBreaksWait unary 调用以调用方 ctx 为基：插件 handler
// 阻塞时调用方取消应立即打断等待（Background 基则须等满 BusinessWaitTimeout）。
func TestProxyPause_CallerCancelBreaksWait(t *testing.T) {
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &blockingPauseClient{}}}, "", "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := proxy.Pause(ctx, &pluginsdkdto.TaskResParam{})
	if err == nil {
		t.Fatal("插件 handler 阻塞时 Pause 应返回错误")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望调用方取消传播（context.Canceled），得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("调用方取消应立即打断等待，实际耗时 %v", elapsed)
	}
}

// TestPullReadCloserRead_HangingRecvTimesOut 插件对 pull 请求 hang（连接活但不响应）：
// Read 在空闲窗口内到期报错并 cancel 会话所属流。
func TestPullReadCloserRead_HangingRecvTimesOut(t *testing.T) {
	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &pullSession{
		sendPull:    func(string, int) error { return nil },
		recvChunk:   func() (*gen.StreamChunk, error) { <-streamCtx.Done(); return nil, streamCtx.Err() },
		cancel:      cancel,
		idleTimeout: 40 * time.Millisecond,
		refCount:    1,
	}
	reader := &pullReadCloser{session: session, role: "image"}

	start := time.Now()
	_, err := reader.Read(make([]byte, 8))
	if err == nil || !strings.Contains(err.Error(), "空闲超时") {
		t.Fatalf("期望空闲超时错误，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时应在缩时窗口内触发，实际耗时 %v", elapsed)
	}
	if streamCtx.Err() == nil {
		t.Fatal("超时应 cancel 会话所属流 ctx")
	}
}

// TestPullReadCloserRead_WindowResetsPerRead 窗口语义为「两次数据之间的最大空闲」而非总时长：
// 三次 Read 各耗时 40ms（单次低于 60ms 窗口）连续执行，累计 120ms 不触发超时。
func TestPullReadCloserRead_WindowResetsPerRead(t *testing.T) {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &pullSession{
		sendPull: func(string, int) error { return nil },
		recvChunk: func() (*gen.StreamChunk, error) {
			time.Sleep(40 * time.Millisecond)
			return &gen.StreamChunk{Role: "image", Payload: &gen.StreamChunk_Data{Data: []byte("x")}}, nil
		},
		cancel:      cancel,
		idleTimeout: 60 * time.Millisecond,
		refCount:    1,
	}
	reader := &pullReadCloser{session: session, role: "image"}

	for i := range 3 {
		n, err := reader.Read(make([]byte, 8))
		if err != nil {
			t.Fatalf("第 %d 次 Read 不应超时（单次等待在窗口内）: %v", i+1, err)
		}
		if n != 1 {
			t.Fatalf("期望读到 1 字节，得到 %d", n)
		}
	}
}

// TestRecvSpecsAndPull_FirstResponseIdleTimeout Start/Resume 首响应阶段（WorkResponse 可选 + Specs
// 声明）插件 hang：空闲窗口内到期报错并取消流。
func TestRecvSpecsAndPull_FirstResponseIdleTimeout(t *testing.T) {
	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _, err := recvSpecsAndPull(
		func(string, int) error { return nil },
		func() (*gen.StreamChunk, error) { <-streamCtx.Done(); return nil, streamCtx.Err() },
		cancel,
		40*time.Millisecond,
	)
	if err == nil || !strings.Contains(err.Error(), "空闲超时") {
		t.Fatalf("期望空闲超时错误，得到 %v", err)
	}
	if streamCtx.Err() == nil {
		t.Fatal("超时应 cancel 所属流 ctx")
	}
}

// heartbeatThenHangingClient 先周期产出心跳块（周期小于空闲窗）、随后静默 hang 的客户端替身：
// 心跳块由后台 goroutine 按周期送达，发满预算次数后停发，流的 Recv 从此阻塞直至流 ctx 取消
// （模拟插件等待期上报心跳、等待点收尾后连接静默）。
type heartbeatThenHangingClient struct {
	gen.WorkFetchServiceClient
}

func (c *heartbeatThenHangingClient) Create(ctx context.Context, _ *gen.CreateRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[gen.CreateChunk], error) {
	beat := make(chan *gen.CreateChunk)
	go func() {
		defer close(beat)
		for range 5 {
			time.Sleep(20 * time.Millisecond)
			select {
			case beat <- heartbeatChunk():
			case <-ctx.Done():
				return
			}
		}
	}()
	return &heartbeatCreateStream{streamCtx: ctx, beat: beat}, nil
}

// heartbeatCreateStream 心跳送达期内返回心跳块，心跳停发后 Recv 静默阻塞的流替身。
type heartbeatCreateStream struct {
	grpc.ClientStream
	streamCtx context.Context
	beat      chan *gen.CreateChunk
}

func (s *heartbeatCreateStream) Recv() (*gen.CreateChunk, error) {
	c, ok := <-s.beat
	if ok {
		return c, nil
	}
	<-s.streamCtx.Done()
	return nil, s.streamCtx.Err()
}

// TestProxyCreate_HeartbeatExtendsWindowThenTimeout 周期心跳维持首块等待越过单个空闲窗
// （心跳到达即重置窗口），心跳停止后连接静默仍按窗超时——hang 检测保留的锚定：
// 心跳延长的是线级窗口，不取消空闲检测本身。
func TestProxyCreate_HeartbeatExtendsWindowThenTimeout(t *testing.T) {
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &heartbeatThenHangingClient{}}}, "", "")
	proxy.readerIdleTimeout = 60 * time.Millisecond

	start := time.Now()
	_, err := proxy.Create(context.Background(), "http://x")
	if err == nil || !strings.Contains(err.Error(), "空闲超时") {
		t.Fatalf("心跳停止后应按空闲窗超时，得到 %v", err)
	}
	// 5 次心跳 × ≥20ms 周期（累计 ≥100ms）越过单个 60ms 窗口，末次心跳后再满一个窗口才超时
	if elapsed := time.Since(start); elapsed < 120*time.Millisecond {
		t.Fatalf("心跳应将首块等待维持过单个空闲窗，实际 %v 即超时", elapsed)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("停跳后应在窗口内超时，实际耗时 %v", elapsed)
	}
}

// dataThenHangClient 首块（mode 流式声明）与首个任务块即达、随后数据停发的客户端替身：
// 流的 Recv 从此静默阻塞直至流 ctx 取消（模拟插件发射中途挂死/死亡：连接活但不产出）。
type dataThenHangClient struct {
	gen.WorkFetchServiceClient
}

func (c *dataThenHangClient) Create(ctx context.Context, _ *gen.CreateRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[gen.CreateChunk], error) {
	head := make(chan *gen.CreateChunk, 2)
	head <- &gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}}
	head <- taskChunk("w-1")
	return &dataThenHangStream{streamCtx: ctx, head: head}, nil
}

// dataThenHangStream 先吐预置数据块、随后 Recv 静默阻塞的流替身（头块通道不关闭，Recv 永远等不到）。
type dataThenHangStream struct {
	grpc.ClientStream
	streamCtx context.Context
	head      chan *gen.CreateChunk
}

func (s *dataThenHangStream) Recv() (*gen.CreateChunk, error) {
	select {
	case c, ok := <-s.head:
		if ok {
			return c, nil
		}
	case <-s.streamCtx.Done():
	}
	<-s.streamCtx.Done()
	return nil, s.streamCtx.Err()
}

// TestProxyCreateStream_PumpIdleTimeoutClosesStream 泵首块之后的数据停发（插件死亡/读挂起）：
// 首块后的每次接收同受空闲窗约束，窗口到期收流——cancel 流 ctx、关闭结果 channel（阶段1
// 退出标准②·停发超时收流），收流原因记进 reason（消费侧流结束后可读，建任务调用带因失败）。
func TestProxyCreateStream_PumpIdleTimeoutClosesStream(t *testing.T) {
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &dataThenHangClient{}}}, "", "")
	proxy.readerIdleTimeout = 40 * time.Millisecond

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式")
	}

	done := make(chan struct{})
	var ids []string
	go func() {
		defer close(done)
		for item := range result.Items() {
			resp := item.Task()
			if resp == nil {
				t.Errorf("期望 task 块条目，得到非 task 形态: %+v", item)
				return
			}
			ids = append(ids, resp.SiteWorkId)
		}
	}()
	start := time.Now()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("数据停发后泵应按空闲窗收流（关闭结果 channel），实际持续阻塞")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("收流应在缩时窗口内完成，实际耗时 %v", elapsed)
	}
	if len(ids) != 1 || ids[0] != "w-1" {
		t.Fatalf("期望停发前 1 个任务已透出，得到 %v", ids)
	}
	// 收流原因可读（happens-before 由 channel close 建立）
	if !strings.Contains(result.Reason(), "空闲超时") {
		t.Fatalf("期望空闲超时记进 reason，得到 %q", result.Reason())
	}
}

// pumpHeartbeatClient 泵窗口期心跳保活的客户端替身：mode 块与首个任务块即达，随后数据停发、
// 仅周期心跳（周期小于空闲窗，累计时长越过单个窗口），心跳预算耗尽后恢复发数据并正常收流。
type pumpHeartbeatClient struct {
	gen.WorkFetchServiceClient
}

func (c *pumpHeartbeatClient) Create(ctx context.Context, _ *gen.CreateRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[gen.CreateChunk], error) {
	ch := make(chan *gen.CreateChunk, 8)
	go func() {
		defer close(ch)
		ch <- &gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}}
		ch <- taskChunk("w-1")
		for range 5 {
			time.Sleep(20 * time.Millisecond)
			ch <- heartbeatChunk()
		}
		ch <- taskChunk("w-2")
	}()
	return &channelCreateStream{ch: ch}, nil
}

// channelCreateStream 以通道为块的流替身：通道关闭后 Recv 返回 io.EOF（正常收尾）。
type channelCreateStream struct {
	grpc.ClientStream
	ch chan *gen.CreateChunk
}

func (s *channelCreateStream) Recv() (*gen.CreateChunk, error) {
	if c, ok := <-s.ch; ok {
		return c, nil
	}
	return nil, io.EOF
}

// TestProxyCreateStream_PumpHeartbeatKeepsWindowAlive 泵空闲窗的心跳块豁免（阶段1 退出标准②）：
// 首块后数据停发期内周期心跳到达（累计 ≥100ms 越过单个 60ms 窗口），泵不误判超时；心跳停后
// 数据恢复，流正常收尾——全部任务透出、reason 为空（心跳重置的是窗口，不取消空闲检测）。
func TestProxyCreateStream_PumpHeartbeatKeepsWindowAlive(t *testing.T) {
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &pumpHeartbeatClient{}}}, "", "")
	proxy.readerIdleTimeout = 60 * time.Millisecond

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式")
	}

	start := time.Now()
	var ids []string
	for item := range result.Items() {
		resp := item.Task()
		if resp == nil {
			t.Fatalf("期望 task 块条目，得到非 task 形态: %+v", item)
		}
		ids = append(ids, resp.SiteWorkId)
	}
	if len(ids) != 2 || ids[0] != "w-1" || ids[1] != "w-2" {
		t.Fatalf("期望 2 个任务按序透出（心跳豁免不误伤收流），得到 %v", ids)
	}
	// 心跳累计 ≥100ms 越过单个 60ms 窗口仍未超时，即豁免生效的证明
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("流应在心跳期（≥100ms）后收尾，实际 %v", elapsed)
	}
	if got := result.Reason(); got != "" {
		t.Fatalf("正常收尾 reason 应为空，得到 %q", got)
	}
}

// scriptedGapClient 首块（mode 流式声明）即达、随后按脚本延迟产出实质块的客户端替身：
// gap1=mode 块到首个任务块的静默时长（模拟冷首域核对：插件在该相位不发心跳，静默即真空窗）；
// gap2=首个任务块之后的静默时长；tail 为 nil 时随后收流（io.EOF），否则再透出一块。
type scriptedGapClient struct {
	gen.WorkFetchServiceClient
	gap1, gap2 time.Duration
	tail       *gen.CreateChunk
}

func (c *scriptedGapClient) Create(ctx context.Context, _ *gen.CreateRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[gen.CreateChunk], error) {
	ch := make(chan *gen.CreateChunk, 4)
	go func() {
		defer close(ch)
		ch <- &gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}}
		time.Sleep(c.gap1)
		ch <- taskChunk("w-1")
		time.Sleep(c.gap2)
		if c.tail != nil {
			ch <- c.tail
		}
	}()
	return &channelCreateStream{ch: ch}, nil
}

// TestProxyCreateStream_PreFirstItemWindowExtendedThenFallsBack 首个实质块前的接收空闲窗
// 放宽为 5×基窗（2026-10-31 复测 B1 修复锚：冷首域核对静默 60-300s 不得误杀）；首个实质块
// 到达后立即回落基窗——同一轮内第二批间静默超基窗即收流。基窗 40ms/扩窗 200ms：gap1=150ms
// 越过基窗仍在扩窗内（泵存活、w-1 透出），gap2=150ms 超回落后的基窗（收流、reason=空闲超时）。
func TestProxyCreateStream_PreFirstItemWindowExtendedThenFallsBack(t *testing.T) {
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &scriptedGapClient{
		gap1: 150 * time.Millisecond,
		gap2: 150 * time.Millisecond,
	}}}, "", "")
	proxy.readerIdleTimeout = 40 * time.Millisecond

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式")
	}

	start := time.Now()
	var ids []string
	for item := range result.Items() {
		resp := item.Task()
		if resp == nil {
			t.Fatalf("期望 task 块条目，得到非 task 形态: %+v", item)
		}
		ids = append(ids, resp.SiteWorkId)
	}
	if len(ids) != 1 || ids[0] != "w-1" {
		t.Fatalf("期望扩窗内首个任务块透出（w-1）、回落基窗后收流，得到 %v", ids)
	}
	if !strings.Contains(result.Reason(), "空闲超时") {
		t.Fatalf("首个实质块后回落基窗，gap2 超窗应收流记原因，得到 %q", result.Reason())
	}
	// gap1（150ms）在扩窗内不收流：全程须等到 gap1 走满见首个块、gap2 静默 40ms（基窗）即收流
	//——若扩窗未生效，gap1 内 40ms 即收流零透出；若未回落基窗，须等 gap2 走满 300ms 后 EOF 干净收尾
	if elapsed := time.Since(start); elapsed < 185*time.Millisecond {
		t.Fatalf("泵应按脚本静默推进（gap1 150ms+基窗 40ms ≥190ms），实际 %v 即收流", elapsed)
	}
	if elapsed := time.Since(start); elapsed >= 290*time.Millisecond {
		t.Fatalf("首个实质块后应回落基窗（gap2 静默 40ms 即收流，非等满 300ms EOF），实际 %v", elapsed)
	}
}

// TestProxyCreateStream_PreFirstItemWindowStillBounded 扩窗不取消挂死检测：mode 块后静默
// 超扩窗（基窗 40ms/扩窗 200ms，gap1=400ms）仍按窗收流——cancel 流 ctx、关闭结果 channel、
// 零实质块透出、reason=空闲超时（前置相位挂死的检测上限=5×基窗，有界）。
func TestProxyCreateStream_PreFirstItemWindowStillBounded(t *testing.T) {
	proxy := NewWorkFetchProxy(&fakeServiceAccessor{client: &transport.GRPCPluginClient{WorkFetch: &scriptedGapClient{
		gap1: 400 * time.Millisecond,
		gap2: 0,
	}}}, "", "")
	proxy.readerIdleTimeout = 40 * time.Millisecond

	result, err := proxy.Create(context.Background(), "http://x")
	if err != nil {
		t.Fatalf("Create 返回错误: %v", err)
	}
	if !result.IsStream() {
		t.Fatal("期望流式模式")
	}

	start := time.Now()
	var ids []string
	for item := range result.Items() {
		resp := item.Task()
		if resp == nil {
			t.Fatalf("期望 task 块条目，得到非 task 形态: %+v", item)
		}
		ids = append(ids, resp.SiteWorkId)
	}
	if len(ids) != 0 {
		t.Fatalf("扩窗内无实质块到达，应零透出，得到 %v", ids)
	}
	if !strings.Contains(result.Reason(), "空闲超时") {
		t.Fatalf("静默超扩窗应按窗收流记原因，得到 %q", result.Reason())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("收流应在扩窗（200ms 级）内完成，实际耗时 %v", elapsed)
	}
}
