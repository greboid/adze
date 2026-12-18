package updater

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// fakeEngine runs one service of image "app" in each project, pulling "new" for it.
type fakeEngine struct {
	images  map[string]string
	running []string
	upErr   error
	onUp    func()
	ups     int
}

func (f *fakeEngine) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	var res client.ImageInspectResult
	id, ok := f.images[ref]
	if !ok {
		id, ok = f.images[ref+":latest"]
	}
	if !ok {
		return res, cerrdefs.ErrNotFound
	}
	res.ID = id
	return res, nil
}

func (f *fakeEngine) ImageTag(_ context.Context, o client.ImageTagOptions) (client.ImageTagResult, error) {
	f.images[o.Target] = o.Source
	return client.ImageTagResult{}, nil
}

func (f *fakeEngine) Pull(context.Context, *composetypes.Project, api.PullOptions) error {
	f.images["app:latest"] = "new"
	return nil
}

func (f *fakeEngine) Up(context.Context, *composetypes.Project, api.UpOptions) error {
	f.ups++
	if f.onUp != nil {
		f.onUp()
	}
	return f.upErr
}

func (f *fakeEngine) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
}

func (f *fakeEngine) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	var res client.ContainerListResult
	for _, p := range f.running {
		res.Items = append(res.Items, container.Summary{Image: "app", Labels: map[string]string{
			api.ProjectLabel: p, api.ServiceLabel: "web", api.WorkingDirLabel: os.TempDir(),
		}})
	}
	return res, nil
}

func (f *fakeEngine) updater(n Notifier, opts ...Option) *Updater {
	loader := &mockProjectLoader{project: &composetypes.Project{Services: composetypes.Services{
		"web": {Name: "web", ContainerSpec: composetypes.ContainerSpec{Image: "app"}},
	}}}
	return NewUpdater(f, f, loader, n, false, opts...)
}

func TestRollbackRef(t *testing.T) {
	// Drover computes the same tag.
	if got, want := rollbackRef("drover-rollback", "web", "nginx"), "drover-rollback:web.5be1ecc7935f"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestHandleUpdate_KeepsReplacedImage(t *testing.T) {
	a, b, c := rollbackRef("kept", "a", "app"), rollbackRef("kept", "b", "app"), rollbackRef("kept", "c", "app")
	upErr := errors.New("unhealthy")
	for name, tc := range map[string]struct {
		repo, before string
		upErr        error
		want         map[string]string
	}{
		"every project sharing it": {"kept", "old", nil, map[string]string{a: "old", b: "old", c: "old", "app:latest": "new"}},
		"failed up":                {"kept", "old", upErr, map[string]string{a: "old", b: "old", c: "old", "app:latest": "new"}},
		"unchanged":                {"kept", "new", nil, map[string]string{"app:latest": "new"}},
		"missing":                  {"kept", "", nil, map[string]string{"app:latest": "new"}},
		"disabled":                 {"", "old", nil, map[string]string{"app:latest": "new"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeEngine{images: map[string]string{}, running: []string{"a", "b"}, upErr: tc.upErr}
			if tc.before != "" {
				f.images["app:latest"] = tc.before
			}
			u := f.updater(NoopNotifier{}, WithRollback(tc.repo, f), WithJobLister(mockJobLister{jobs: []Job{testJob("c", "job", "app")}}))
			if err := u.HandleUpdate(context.Background(), "app", "latest"); !errors.Is(err, tc.upErr) {
				t.Fatalf("got error %v, want %v", err, tc.upErr)
			}
			if !maps.Equal(f.images, tc.want) {
				t.Errorf("images %v, want %v", f.images, tc.want)
			}
		})
	}
}

func TestHandleUpdate_SkipsProjectStoppedMeanwhile(t *testing.T) {
	f := &fakeEngine{images: map[string]string{}, running: []string{"a", "b"}}
	f.onUp = func() { f.running = []string{"a"} }
	n := &recordingNotifier{}
	if err := f.updater(n).HandleUpdate(context.Background(), "app", "latest"); err != nil {
		t.Fatal(err)
	}
	if f.ups != 1 {
		t.Errorf("Up called %d times, want 1", f.ups)
	}
	if want := []string{"pending:a", "success:a", "pending:b", "skipped:b"}; !slices.Equal(n.events, want) {
		t.Errorf("notifications %v, want %v", n.events, want)
	}
}
