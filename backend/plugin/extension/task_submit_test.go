package extension

import (
	"context"
	"github.com/library-squirrel/backend/base/model/dto"
	"github.com/library-squirrel/backend/plugin/settingresolver"
	sdk "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/transport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"net"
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

type submitGate struct{ ParticipationTruth }

func (submitGate) EntryActive(_ string, _ settingresolver.Point, id string) (bool, bool) {
	return id != "off", true
}

type submitStub struct{ TaskCreateProvider }

func (submitStub) Submission(plugin, id, site string) sdk.SubmitConsumer {
	return func(_ context.Context, ch <-chan *sdk.CreateStreamItem, end *sdk.SubmitOutcome) *sdk.SubmitReceipt {
		for range ch {
		}
		return &sdk.SubmitReceipt{State: sdk.SubmitComplete, Detail: plugin + "/" + id + "/" + site}
	}
}
func TestSubmitBoundIdentity(t *testing.T) {
	l := &Loader{workFetchRegistry: NewWorkFetchRegistry(), siteBrowserRegistry: NewSiteBrowserRegistry(), processes: map[string]*pluginEntry{}, participation: submitGate{}}
	for _, key := range []string{"own", "other"} {
		info := &PluginInfo{PublicID: key, WorkFetch: []dto.WorkFetchDeclaration{{ID: key, SiteKey: "site"}, {ID: "off"}}}
		if err := l.registerDeclaredExtensions(info); err != nil {
			t.Fatal(err)
		}
		l.processes[key] = &pluginEntry{info: info, services: &transport.GRPCPluginClient{}}
	}
	s := grpc.NewServer()
	transport.RegisterHostService(s, transport.HostDeps{ResolveSubmit: l.submitResolver("own", l.processes["own"].info, submitStub{})})
	c := transport.NewPluginContextClient(submitConn(t, s))
	for _, id := range []string{"own", "other", "off", "missing"} {
		r, e := c.SubmitTasks(context.Background(), id, func(_ context.Context, emit func(string, *sdk.CreateStreamItem) error) error {
			return emit("a", sdk.TaskItem(&sdk.TaskCreateResponse{}))
		})
		if e != nil || id == "own" && r.Detail != "own/own/site" || id != "own" && r.State != sdk.SubmitRejected {
			t.Fatal(id, r, e)
		}
	}
}
