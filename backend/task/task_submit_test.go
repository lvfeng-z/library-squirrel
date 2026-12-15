package task

import (
	"context"
	"github.com/library-squirrel/backend/plugin/extension"
	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	"github.com/lvfeng-z/library-squirrel-sdk/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"io"
	"net"
	"sync/atomic"
	"testing"
)

func submitConn(t *testing.T, s *grpc.Server) *grpc.ClientConn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(ln)
	t.Cleanup(s.Stop)
	c, err := grpc.NewClient("passthrough:///"+ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

type wireFixture struct {
	gen.UnimplementedWorkFetchServiceServer
	conn  *grpc.ClientConn
	items []*dto.CreateStreamItem
	mode  string
	calls atomic.Int32
}

func (w *wireFixture) GetServices(string) (*transport.GRPCPluginClient, bool) {
	return &transport.GRPCPluginClient{WorkFetch: gen.NewWorkFetchServiceClient(w.conn)}, true
}
func (w *wireFixture) Create(_ *gen.CreateRequest, stream grpc.ServerStreamingServer[gen.CreateChunk]) error {
	w.calls.Add(1)
	if err := stream.Send(&gen.CreateChunk{Payload: &gen.CreateChunk_Mode{Mode: &gen.CreateMode{IsStream: true}}}); err != nil {
		return err
	}
	for _, it := range w.items {
		c := &gen.CreateChunk{}
		if it.Task() != nil {
			c.Payload = &gen.CreateChunk_Task{Task: it.Task()}
		} else {
			c.Payload = &gen.CreateChunk_ChildrenBatch{ChildrenBatch: it.ChildrenBatch()}
		}
		if err := stream.Send(c); err != nil {
			return err
		}
	}
	switch w.mode {
	case "disconnect":
		return io.ErrUnexpectedEOF
	case "cancel":
		return stream.Send(&gen.CreateChunk{Payload: &gen.CreateChunk_Intent{Intent: &gen.CreateIntent{Kind: gen.CreateIntentKind_CREATE_INTENT_KIND_CANCELLED}}})
	}
	return nil
}

type loseReceipt struct{ grpc.ServerStream }

func (loseReceipt) SendMsg(any) error { return io.ErrUnexpectedEOF }

func TestSubmitWireDatabase(t *testing.T) {
	for _, tc := range []struct {
		name, trigger              string
		rows, kept, failed, rolled int
	}{
		{"batch", "CREATE TRIGGER reject_batch BEFORE INSERT ON task WHEN NEW.pid IS NOT NULL BEGIN SELECT RAISE(ABORT,'batch'); END", 0, 0, 2, 0},
		{"invalid-last", "", 0, 0, 1, 1},
		{"cleanup", "CREATE TRIGGER reject_cleanup BEFORE DELETE ON task BEGIN SELECT RAISE(ABORT,'cleanup'); END", 3, 0, 0, 0},
		{"disconnect", "", 0, 0, 0, 2},
		{"cancel", "", 3, 2, 0, 0},
		{"missing", "", 1, 1, 1, 0},
		{"multi", "", 5, 3, 0, 0},
		{"lost", "", 3, 2, 0, 0},
	} {
		for _, route := range []string{"direct", "url"} {
			if route == "url" && tc.name == "lost" {
				continue
			}
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				svc, db := newRealDBStreamService(t)
				if tc.trigger != "" {
					if err := db.Exec(tc.trigger).Error; err != nil {
						t.Fatal(err)
					}
				}
				child := childOf("second", "2")
				if tc.name == "invalid-last" {
					child.SiteKey = "unknown-site"
				}
				items := []*dto.CreateStreamItem{dto.TaskItem(parentBlockOf("p", "parent", childOf("first", "1"))), batchItem("p", tc.name != "cleanup" && tc.name != "disconnect", child)}
				ids := []string{"A", "A"}
				if tc.name == "missing" {
					items = []*dto.CreateStreamItem{dto.TaskItem(&dto.TaskCreateResponse{TaskName: "leaf", SiteKey: testSiteKey}), dto.TaskItem(parentBlockOf("", "parent", child))}
					ids[1] = "B"
				}
				if tc.name == "multi" {
					items = []*dto.CreateStreamItem{items[0], dto.TaskItem(parentBlockOf("p", "parent", child)), dto.TaskItem(parentBlockOf("q", "other", childOf("third", "3")))}
					ids = append(ids, "B")
				}
				w := &wireFixture{items: items, mode: tc.name}
				var calls atomic.Int32
				s := grpc.NewServer(grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
					if tc.name == "lost" {
						return handler(srv, loseReceipt{ss})
					}
					return handler(srv, ss)
				}))
				gen.RegisterWorkFetchServiceServer(s, w)
				transport.RegisterHostService(s, transport.HostDeps{ResolveSubmit: func(id string) (dto.SubmitConsumer, func() bool) {
					calls.Add(1)
					return svc.Submission("pub", id, testSiteKey), func() bool { return id == "ext" }
				}})
				w.conn = submitConn(t, s)
				ctx := context.Background()
				if route == "url" {
					svc.workFetchGetter = &fakeWorkFetchGetter{handlers: map[string]dto.WorkFetcher{"pub/ext": extension.NewWorkFetchProxy(w, "pub", "ext")}}
					svc.urlListener = newURLListenerService(namedListener("pub", "P", "ext"))
					svc.disambigMemory = missDisambigMemory{}
					r, e := svc.CreateTaskByURL(ctx, "http://x")
					if e != nil || r == nil || r.AddedQuantity != tc.kept || w.calls.Load() != 1 {
						t.Fatalf("url=%+v err=%v", r, e)
					}
				} else {
					var r *dto.SubmitReceipt
					var err error
					if tc.name == "disconnect" {
						st, e := gen.NewHostServiceClient(w.conn).SubmitTasks(ctx)
						if e != nil {
							t.Fatal(e)
						}
						for _, f := range []*gen.SubmitFrame{{Body: &gen.SubmitFrame_ExtensionId{ExtensionId: "ext"}}, {ItemId: "A", Body: &gen.SubmitFrame_Task{Task: items[0].Task()}}, {ItemId: "A", Body: &gen.SubmitFrame_Batch{Batch: items[1].ChildrenBatch()}}} {
							if e = st.Send(f); e != nil {
								t.Fatal(e)
							}
						}
						r, err = st.CloseAndRecv()
					} else {
						r, err = transport.NewPluginContextClient(w.conn).SubmitTasks(ctx, "ext", func(_ context.Context, emit func(string, *dto.CreateStreamItem) error) error {
							for i, it := range items {
								if e := emit(ids[i], it); e != nil {
									return e
								}
							}
							if tc.name == "cancel" {
								return context.Canceled
							}
							return nil
						})
					}
					if calls.Load() != 1 || w.calls.Load() != 0 {
						t.Fatal("重放或回调")
					}
					if tc.name == "lost" {
						if err == nil || r.State != dto.SubmitUnknown {
							t.Fatal(r, err)
						}
					} else if err != nil || r.Retained != int64(tc.kept) || r.Failed != int64(tc.failed) || r.RolledBack != int64(tc.rolled) {
						t.Fatal(r, err)
					}
					if tc.name == "cleanup" && r.State != dto.SubmitUnknown {
						t.Fatal(r)
					}
					if tc.name == "missing" && (len(r.Items) != 2 || r.Items[0].State != dto.SubmitComplete || r.Items[1].State != dto.SubmitNone) {
						t.Fatal(r)
					}
				}
				assertTableCount(t, db, "task", tc.rows)
				assertTableCount(t, db, "work_task", tc.rows)
			})
		}
	}
}
