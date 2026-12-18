package updater

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"reflect"
	"slices"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

type mockJobLister struct {
	jobs []Job
	err  error
}

func (m mockJobLister) ListJobs(context.Context) ([]Job, error) { return m.jobs, m.err }

func testJob(project, name, image string, extra ...string) Job {
	labels := map[string]string{
		api.ProjectLabel:    project,
		api.ServiceLabel:    name,
		api.WorkingDirLabel: "/opt/" + project,
	}
	for _, l := range extra {
		labels[l] = ""
	}
	return Job{Name: project + "." + name, Image: image, Labels: labels}
}

func TestHandleUpdate_Jobs(t *testing.T) {
	jobs := []Job{
		testJob("backups", "bailer", "registry.example.com/bailer:dev"),
		testJob("backups", "retention", "registry.example.com/bailer:dev"),
		testJob("other", "excluded", "registry.example.com/bailer:dev", excludeLabel),
		testJob("included", "job", "registry.example.com/bailer:dev", includeLabel),
		testJob("tag", "job", "registry.example.com/bailer:latest"),
		testJob("image", "job", "registry.example.com/cleanup:dev"),
		{Name: "unlabelled", Image: "registry.example.com/bailer:dev"},
	}
	for name, tc := range map[string]struct {
		includeOnly bool
		want        map[string][]string
		events      []string
	}{
		"exclude": {false, map[string][]string{"backups": {"bailer", "retention"}, "included": {"job"}},
			[]string{"pending:backups", "success:backups", "pending:included", "success:included"}},
		"include only": {true, map[string][]string{"included": {"job"}},
			[]string{"pending:included", "success:included"}},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &mockComposeUpRunner{}
			n := &recordingNotifier{}
			u := NewUpdater(runner, &mockContainerLister{}, nil, n, tc.includeOnly, WithJobLister(mockJobLister{jobs: jobs}))
			if err := u.HandleUpdate(context.Background(), "registry.example.com/bailer", "dev"); err != nil {
				t.Fatal(err)
			}
			got := map[string][]string{}
			for _, p := range runner.pulled {
				names := p.ServiceNames()
				slices.Sort(names)
				got[p.Name] = names
				for _, s := range p.Services {
					if s.Image != "registry.example.com/bailer:dev" {
						t.Errorf("pulled image %q", s.Image)
					}
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("pulled %v, want %v", got, tc.want)
			}
			if !slices.Equal(n.events, tc.events) {
				t.Errorf("notifications %v, want %v", n.events, tc.events)
			}
			if runner.called.Load() {
				t.Error("expected Up not to be called for jobs")
			}
		})
	}
}

func TestHandleUpdate_JobErrors(t *testing.T) {
	want := errors.New("failed")
	jobs := []Job{testJob("backups", "bailer", "bailer")}
	for name, u := range map[string]*Updater{
		"list": NewUpdater(&mockComposeUpRunner{}, &mockContainerLister{}, nil, NoopNotifier{}, false, WithJobLister(mockJobLister{err: want})),
		"pull": NewUpdater(&mockComposeUpRunner{pullErr: want}, &mockContainerLister{}, nil, NoopNotifier{}, false, WithJobLister(mockJobLister{jobs: jobs})),
	} {
		if err := u.HandleUpdate(context.Background(), "bailer", "latest"); !errors.Is(err, want) {
			t.Errorf("%s: got error %v", name, err)
		}
	}
}

func TestHandleUpdate_JobInUpdatedProject(t *testing.T) {
	web := testJob("app", "web", "app")
	runner := &mockComposeUpRunner{}
	loader := &mockProjectLoader{project: &composetypes.Project{
		Name:     "app",
		Services: composetypes.Services{"web": {Name: "web", ContainerSpec: composetypes.ContainerSpec{Image: "app"}}},
		Jobs:     composetypes.Jobs{"cleanup": {Name: "cleanup"}},
	}}
	u := NewUpdater(runner, &mockContainerLister{containers: []container.Summary{{Image: "app", Labels: web.Labels}}}, loader, NoopNotifier{}, false,
		WithJobLister(mockJobLister{jobs: []Job{testJob("app", "cleanup", "app")}}))
	if err := u.HandleUpdate(context.Background(), "app", "latest"); err != nil {
		t.Fatal(err)
	}
	if !runner.called.Load() {
		t.Fatal("expected Up to be called")
	}
	if len(runner.pulled) != 1 {
		t.Errorf("pulled %d times, want once for a project already updated", len(runner.pulled))
	}
	if len(runner.project.Jobs) != 0 {
		t.Error("expected no jobs to be registered by Up")
	}
	if _, ok := runner.project.AllJobs()["cleanup"]; !ok {
		t.Error("expected job to stay declared so it is not removed as an orphan")
	}
}

func TestFindComposeProjects_SkipsJobContainers(t *testing.T) {
	job := testJob("backups", "bailer", "bailer", jobContainerLabel)
	u := NewUpdater(nil, &mockContainerLister{containers: []container.Summary{{Image: job.Image, Labels: job.Labels}}}, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "bailer", "latest")
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 0 {
		t.Errorf("expected no projects, got %+v", projects)
	}
}

type testEngine struct{ addr string }

func (e testEngine) Dialer() func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", e.addr)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func serveJobs(t *testing.T, reply string, err error) testEngine {
	t.Helper()
	l := listen(t)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, s grpc.ServerStream) error {
		if m, _ := grpc.MethodFromServerStream(s); m != "/"+jobsAPI+"Jobs/List" {
			t.Errorf("unexpected method %s", m)
		}
		if err != nil {
			return err
		}
		request, err := newJobsMessage("ListRequest")
		if err != nil {
			return err
		}
		if err := s.RecvMsg(request); err != nil {
			return err
		}
		out, err := newJobsMessage("ListReply")
		if err != nil {
			return err
		}
		if err := protojson.Unmarshal([]byte(reply), out); err != nil {
			return err
		}
		return s.SendMsg(out)
	}))
	go srv.Serve(l)
	t.Cleanup(srv.Stop)
	return testEngine{l.Addr().String()}
}

func jobsReply(spec string) string {
	return `{"jobs":[{"id":"1","name":"backups.bailer","nextFireAtNano":"123456","spec":{"containerSpec":"` +
		base64.StdEncoding.EncodeToString([]byte(spec)) + `"}}]}`
}

func TestListJobs(t *testing.T) {
	engine := serveJobs(t, jobsReply(`{"Image":"registry.example.com/bailer:dev","Labels":{"a":"b"},"HostConfig":{"Runtime":"runcage"}}`), nil)
	got, err := EngineJobLister{engine}.ListJobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Job{{Name: "backups.bailer", Image: "registry.example.com/bailer:dev", Labels: map[string]string{"a": "b"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestListJobs_Errors(t *testing.T) {
	if jobs, err := (EngineJobLister{serveJobs(t, "", status.Error(codes.Unimplemented, "off"))}).ListJobs(context.Background()); err != nil || jobs != nil {
		t.Errorf("extension off: got %v, %v", jobs, err)
	}
	if _, err := (EngineJobLister{serveJobs(t, "", status.Error(codes.Unavailable, "not ready"))}).ListJobs(context.Background()); err == nil {
		t.Error("not ready: expected error")
	}
	if _, err := (EngineJobLister{serveJobs(t, jobsReply("{"), nil)}).ListJobs(context.Background()); err == nil {
		t.Error("malformed container spec: expected error")
	}
}

func TestListJobs_HTTP1Engine(t *testing.T) {
	l := listen(t)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.Read(make([]byte, 1024))
				c.Write([]byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			}()
		}
	}()
	if jobs, err := (EngineJobLister{testEngine{l.Addr().String()}}).ListJobs(context.Background()); err != nil || jobs != nil {
		t.Errorf("got %v, %v", jobs, err)
	}
}
