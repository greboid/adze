package updater

import (
	"context"
	"maps"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
)

func TestHandleUpdate_KeepsLabels(t *testing.T) {
	type labels = map[string]string
	for name, tc := range map[string]struct {
		keep       []string
		containers []labels
		want       labels
	}{
		"disabled":        {nil, []labels{{"a": "1"}}, labels{}},
		"only named":      {[]string{"a", "b"}, []labels{{"a": "1", "b": "2", "c": "3"}}, labels{"a": "1", "b": "2"}},
		"missing":         {[]string{"a"}, []labels{{"c": "3"}}, labels{}},
		"replicas agree":  {[]string{"a"}, []labels{{"a": "1"}, {"a": "1"}}, labels{"a": "1"}},
		"replicas differ": {[]string{"a"}, []labels{{"a": "1"}, {"a": "2"}, {"a": "2"}}, labels{}},
		"replica without": {[]string{"a"}, []labels{{"a": "1"}, {}}, labels{}},
		"later replica":   {[]string{"a"}, []labels{{}, {"a": "1"}}, labels{}},
		"one-off ignored": {[]string{"a"}, []labels{{"a": "1"}, {"a": "2", api.OneoffLabel: "True"}}, labels{"a": "1"}},
		"job ignored":     {[]string{"a"}, []labels{{"a": "1"}, {"a": "2", jobContainerLabel: "x"}}, labels{"a": "1"}},
		"other service":   {[]string{"a"}, []labels{{"a": "1"}, {"a": "2", api.ServiceLabel: "db"}}, labels{"a": "1"}},
		"other project":   {[]string{"a"}, []labels{{"a": "1"}, {"a": "2", api.ProjectLabel: "other"}}, labels{"a": "1"}},
		"compose label":   {[]string{api.ServiceLabel}, []labels{{}}, labels{}},
	} {
		t.Run(name, func(t *testing.T) {
			lister := &mockContainerLister{}
			for _, l := range tc.containers {
				all := labels{api.ProjectLabel: "p", api.ServiceLabel: "web", api.WorkingDirLabel: "/opt/p"}
				maps.Copy(all, l)
				image := "app"
				if all[api.ProjectLabel] != "p" {
					image = "unrelated"
				}
				lister.containers = append(lister.containers, container.Summary{Image: image, Labels: all})
			}
			runner := &mockComposeUpRunner{}
			loader := &mockProjectLoader{project: &composetypes.Project{Name: "p", Services: composetypes.Services{
				"web": {Name: "web", ContainerSpec: composetypes.ContainerSpec{Image: "app"}},
			}}}
			u := NewUpdater(runner, lister, loader, NoopNotifier{}, false, WithKeepLabels(tc.keep))
			if err := u.HandleUpdate(context.Background(), "app", "latest"); err != nil {
				t.Fatal(err)
			}
			got := maps.Clone(map[string]string(runner.project.Services["web"].CustomLabels))
			if got[api.ServiceLabel] != "web" || got[api.ProjectLabel] != "p" {
				t.Errorf("compose labels missing from %v", got)
			}
			for _, l := range []string{api.ProjectLabel, api.ServiceLabel, api.VersionLabel, api.WorkingDirLabel, api.ConfigFilesLabel, api.OneoffLabel} {
				delete(got, l)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("kept %v, want %v", got, tc.want)
			}
		})
	}
}
