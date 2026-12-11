package extension

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/pluginpreference"

	pluginsdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	pluginsdktransport "github.com/lvfeng-z/library-squirrel-sdk/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// 本文件是宿主侧适配器的调用上下文透传用例：插件侧取消调用后，主程序处理器
//（gRPC 服务端 → HostDeps 适配器 → 插件上下文核心 → 各域服务）收到的上下文随之
// 取消——主程序里为这次调用干活的数据库读写不再跑完，不留孤儿协程。链路取真实
// 形态：真 gRPC 服务端 + SDK HostServiceServer/LibraryQuery 服务端 + 生产适配器
//（与 LoadPluginProcess 的 HostDeps 装配同构），仅服务层以替身注入——替身模拟
// 慢数据库读写：收到上下文后阻塞在其取消上。覆盖四个取消敏感面各一个方法：
// 设置写入（单条写）、偏好写入（单条写）、建任务（落库链）、库查询（只读）。

// ctxRecordingService 调用上下文记录器：服务替身经 hold 进入「干活中」并阻塞，
// 记录取用时机与收到的上下文
type ctxRecordingService struct {
	mu       sync.Mutex
	received context.Context
	started  chan struct{}
}

func newCtxRecordingService() *ctxRecordingService {
	return &ctxRecordingService{started: make(chan struct{})}
}

// hold 记录调用上下文后阻塞至其取消（慢读写的替身形态：取消到达即返回）
func (r *ctxRecordingService) hold(ctx context.Context) error {
	r.mu.Lock()
	r.received = ctx
	r.mu.Unlock()
	close(r.started)
	<-ctx.Done()
	return ctx.Err()
}

func (r *ctxRecordingService) captured() context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.received
}

// recordingStorageService 存储服务替身：全部方法记录调用上下文并阻塞至取消
type recordingStorageService struct {
	recorder *ctxRecordingService
}

func (s *recordingStorageService) GetValue(ctx context.Context, pluginID int64, key string) (*pluginsdkdto.StorageValue, error) {
	return nil, s.recorder.hold(ctx)
}

func (s *recordingStorageService) SetValue(ctx context.Context, pluginID int64, key, value string, schemaVersion int64) error {
	return s.recorder.hold(ctx)
}

func (s *recordingStorageService) SetValueEncrypted(ctx context.Context, pluginID int64, key, value string, schemaVersion int64) error {
	return s.recorder.hold(ctx)
}

func (s *recordingStorageService) DeleteValue(ctx context.Context, pluginID int64, key string) error {
	return s.recorder.hold(ctx)
}

func (s *recordingStorageService) GetAllValues(ctx context.Context, pluginID int64) (map[string]*pluginsdkdto.StorageValue, error) {
	return nil, s.recorder.hold(ctx)
}

// recordingPreferenceService 偏好服务替身：全部方法记录调用上下文并阻塞至取消
type recordingPreferenceService struct {
	recorder *ctxRecordingService
}

func (s *recordingPreferenceService) Get(ctx context.Context, pluginID int64, prefKey string) (*pluginpreference.PreferenceValue, error) {
	return nil, s.recorder.hold(ctx)
}

func (s *recordingPreferenceService) Set(ctx context.Context, pluginID int64, prefKey string, value *pluginpreference.PreferenceValue) error {
	return s.recorder.hold(ctx)
}

func (s *recordingPreferenceService) ListKeys(ctx context.Context, pluginID int64) ([]string, error) {
	return nil, s.recorder.hold(ctx)
}

// recordingTaskCreateService 建任务服务替身：记录调用上下文并阻塞至取消
type recordingTaskCreateService struct {
	recorder *ctxRecordingService
}

func (s *recordingTaskCreateService) CreateTaskByURL(ctx context.Context, url string) (*pluginsdkdto.CreateTaskResult, error) {
	return nil, s.recorder.hold(ctx)
}

// recordingWorkQuerySource work 域查询替身：仅 GetById 记录调用上下文并阻塞至取消
//（本用例只经 GetWorkById 走读路径），其余方法经接口嵌入满足签名
type recordingWorkQuerySource struct {
	WorkQuerySource
	recorder *ctxRecordingService
}

func (s *recordingWorkQuerySource) GetById(ctx context.Context, id int64) (*entity.Work, error) {
	return nil, s.recorder.hold(ctx)
}

// TestHostDepsAdaptersPropagatePluginSideCancel 插件侧放弃等待（调用方取消）后，
// 主程序处理器收到的上下文随之取消。适配器若丢弃调用上下文改以 Background 为基，
// 服务替身将永久阻塞在 Background 上，用例在「服务侧收到调用」或「调用返回」两处
// 等待上超时失败。
func TestHostDepsAdaptersPropagatePluginSideCancel(t *testing.T) {
	storageRec := newCtxRecordingService()
	prefRec := newCtxRecordingService()
	taskRec := newCtxRecordingService()
	worksRec := newCtxRecordingService()

	pluginCtx, ok := NewPluginContext(PluginContextDeps{
		PluginInfo: &PluginInfo{ID: 7, PublicID: "pub-a", Name: "插件A", ConfigSchemaVersion: 2},
		RootPath:   "D:/data",
		Storage:    &recordingStorageService{recorder: storageRec},
		TaskCreate: &recordingTaskCreateService{recorder: taskRec},
		LibraryQuery: NewLibraryQueryProvider(LibraryQueryDeps{
			Works: &recordingWorkQuerySource{recorder: worksRec},
		}),
		Preference: &recordingPreferenceService{recorder: prefRec},
	}).(*pluginContext)
	if !ok {
		t.Fatal("NewPluginContext 应返回主程序内部的插件上下文具体类型")
	}

	// 生产同构的 HostDeps 装配（LoadPluginProcess 的适配器一段）
	hostDeps := pluginsdktransport.HostDeps{
		StorageProvider:      &hostStorageProvider{pluginCtx: pluginCtx},
		PluginRootProvider:   &hostPluginRootProvider{pluginCtx: pluginCtx},
		TaskCreateProvider:   &hostTaskCreateProvider{pluginCtx: pluginCtx},
		LibraryQueryProvider: &hostLibraryQueryProvider{pluginCtx: pluginCtx},
		PreferenceProvider:   &hostPreferenceProvider{pluginCtx: pluginCtx},
		ProxyResolveProvider: &hostProxyResolveProvider{pluginCtx: pluginCtx},
	}

	// 真服务端：HostService + LibraryQuery（SDK 服务端把调用上下文交给各 Provider）
	lis := bufconn.Listen(1 << 20)
	grpcSrv := grpc.NewServer()
	pluginsdktransport.RegisterHostService(grpcSrv, hostDeps)
	serveErr := make(chan error, 1)
	go func() { serveErr <- grpcSrv.Serve(lis) }()
	t.Cleanup(grpcSrv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.DialContext(context.Background())
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("建 gRPC 客户端失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	hostClient := gen.NewHostServiceClient(conn)
	queryClient := gen.NewLibraryQueryClient(conn)

	cases := []struct {
		name     string
		invoke   func(ctx context.Context) error
		recorder *ctxRecordingService
	}{
		{"设置写入", func(ctx context.Context) error {
			_, err := hostClient.SetValue(ctx, &gen.StorageEntryRequest{Key: "k", Value: "v"})
			return err
		}, storageRec},
		{"偏好写入", func(ctx context.Context) error {
			_, err := hostClient.SetPreference(ctx, &gen.PreferenceEntryRequest{Key: "k", Value: &gen.PreferenceValue{Data: "1"}})
			return err
		}, prefRec},
		{"建任务", func(ctx context.Context) error {
			_, err := hostClient.CreateTask(ctx, &gen.CreateTaskRequest{Url: "http://x"})
			return err
		}, taskRec},
		{"库查询", func(ctx context.Context) error {
			_, err := queryClient.GetWorkById(ctx, &gen.GetWorkByIdRequest{WorkId: 1})
			return err
		}, worksRec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- tc.invoke(ctx) }()

			// 服务侧已收到调用、进入「干活中」
			select {
			case <-tc.recorder.started:
			case <-time.After(3 * time.Second):
				t.Fatal("服务侧未收到调用（链路未通或适配器未透传）")
			}

			// 插件侧放弃等待：取消本次调用
			cancel()

			var rpcErr error
			select {
			case err := <-errCh:
				rpcErr = err
				if err == nil {
					t.Fatal("调用方取消后调用应返回错误")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("调用方取消后调用未返回")
			}
			got := tc.recorder.captured()
			if got == nil {
				t.Fatal("服务侧未记录到调用上下文")
			}
			// 客户端取消先行返回，服务侧取消经 HTTP/2 流重置异步到达：等待而非即读
			select {
			case <-got.Done():
				if err := got.Err(); !errors.Is(err, context.Canceled) {
					t.Fatalf("插件侧取消后，主程序处理器内的上下文随之取消但原因异常: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("插件侧取消后，主程序处理器内的上下文未随之取消（客户端错误: %v）", rpcErr)
			}
		})
	}
}
