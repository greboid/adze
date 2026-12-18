package updater

import (
	"context"
	"errors"
	"fmt"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
)

func TestFindComposeProjects_MatchingContainer(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(projects))
	}
	if projects[0].ProjectName != "myproject" {
		t.Errorf("expected project name %q, got %q", "myproject", projects[0].ProjectName)
	}
	if projects[0].WorkingDir != "/opt/myapp" {
		t.Errorf("expected working dir %q, got %q", "/opt/myapp", projects[0].WorkingDir)
	}
}

func TestFindComposeProjects_ListedByID(t *testing.T) {
	summary := func(id string) container.Summary {
		return container.Summary{
			ID:    id,
			Image: "sha256:85b4344992d7",
			Labels: map[string]string{
				api.ProjectLabel:    id,
				api.WorkingDirLabel: "/opt/" + id,
			},
		}
	}
	created := func(image string) container.InspectResponse {
		return container.InspectResponse{Config: &container.Config{Image: image}}
	}
	lister := &mockContainerLister{
		containers: []container.Summary{summary("gone"), summary("match"), summary("other"), summary("tag")},
		mockContainerInspector: mockContainerInspector{containers: map[string]container.InspectResponse{
			"match": created("registry.example.com/myapp"),
			"other": created("registry.example.com/other"),
			"tag":   created("registry.example.com/myapp:dev"),
		}},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "registry.example.com/myapp", "latest")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(projects) != 1 || projects[0].ProjectName != "match" {
		t.Errorf("expected only project %q, got %+v", "match", projects)
	}
}

func TestFindComposeProjects_NoMatch(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "otherapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "other",
					api.WorkingDirLabel: "/opt/other",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 0 {
		t.Fatalf("expected 0 projects, got %d", len(projects))
	}
}

func TestFindComposeProjects_Deduplicates(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project (deduplicated), got %d", len(projects))
	}
}

func TestFindComposeProjects_SkipsNonCompose(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image:  "myapp:latest",
				Labels: map[string]string{},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 0 {
		t.Fatalf("expected 0 projects for non-compose container, got %d", len(projects))
	}
}

func TestFindComposeProjects_ListError(t *testing.T) {
	lister := &mockContainerLister{
		err: fmt.Errorf("docker error"),
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	_, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestFindComposeProjects_ExcludedContainer(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml",
					excludeLabel:         "true",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 0 {
		t.Fatalf("expected 0 projects for excluded container, got %d", len(projects))
	}
}

func TestFindComposeProjects_ExcludedDoesNotAffectOthers(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "excluded-project",
					api.WorkingDirLabel:  "/opt/excluded",
					api.ConfigFilesLabel: "/opt/excluded/docker-compose.yml",
					excludeLabel:         "true",
				},
			},
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "included-project",
					api.WorkingDirLabel:  "/opt/included",
					api.ConfigFilesLabel: "/opt/included/docker-compose.yml",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(projects))
	}
	if projects[0].ProjectName != "included-project" {
		t.Errorf("expected project name %q, got %q", "included-project", projects[0].ProjectName)
	}
}

func TestHandleUpdate_NoProjects(t *testing.T) {
	lister := &mockContainerLister{containers: nil}
	up := &mockComposeUpRunner{}
	u := NewUpdater(up, lister, nil, NoopNotifier{}, false)

	err := u.HandleUpdate(context.Background(), "nonexistent:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if up.called.Load() {
		t.Error("expected Up not to be called when no projects found")
	}
}

func TestHandleUpdate_WithProject(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml",
				},
			},
		},
	}

	loader := &mockProjectLoader{
		project: &composetypes.Project{
			Services: composetypes.Services{
				"web": {Name: "web", ContainerSpec: composetypes.ContainerSpec{Image: "myapp"}},
				"db":  {Name: "db", ContainerSpec: composetypes.ContainerSpec{Image: "postgres"}},
			},
		},
	}
	up := &mockComposeUpRunner{}
	u := NewUpdater(up, lister, loader, NoopNotifier{}, false)

	err := u.HandleUpdate(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !up.called.Load() {
		t.Error("expected Up to be called")
	}
	if len(up.pulled) != 1 || len(up.pulled[0].Services) != 1 || up.pulled[0].Services["web"].PullPolicy != "always" {
		t.Errorf("expected only web to be pulled, got %v", up.pulled)
	}
	for name, s := range up.project.Services {
		if s.PullPolicy == "always" {
			t.Errorf("expected Up not to pull %s", name)
		}
	}
}

func TestHandleUpdate_ComposeUpError(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
		},
	}

	loader := &mockProjectLoader{
		project: &composetypes.Project{
			Services: composetypes.Services{
				"web": {Name: "web"},
			},
		},
	}
	upErr := fmt.Errorf("compose up failed")
	up := &mockComposeUpRunner{err: upErr}
	u := NewUpdater(up, lister, loader, NoopNotifier{}, false)

	err := u.HandleUpdate(context.Background(), "myapp:latest", "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var updateErrors *UpdateErrors
	if !errors.As(err, &updateErrors) {
		t.Fatalf("expected UpdateErrors, got: %T: %v", err, err)
	}
	if len(updateErrors.Errors) != 1 {
		t.Fatalf("expected 1 error, got %d", len(updateErrors.Errors))
	}
	var projErr *ProjectUpdateError
	if !errors.As(updateErrors.Errors[0], &projErr) {
		t.Fatalf("expected ProjectUpdateError, got: %T: %v", updateErrors.Errors[0], updateErrors.Errors[0])
	}
	if projErr.Project != "myproject" {
		t.Errorf("expected project myproject, got %s", projErr.Project)
	}
	if !errors.Is(err, upErr) {
		t.Errorf("expected error chain to contain upErr, got: %v", err)
	}
}

func TestHandleUpdate_ProjectLoadError(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
		},
	}

	loader := &mockProjectLoader{err: fmt.Errorf("load failed")}
	up := &mockComposeUpRunner{}
	u := NewUpdater(up, lister, loader, NoopNotifier{}, false)

	err := u.HandleUpdate(context.Background(), "myapp:latest", "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestHandleUpdate_MultipleConfigFiles(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml,/opt/myapp/docker-compose.override.yml",
				},
			},
		},
	}

	loader := &mockProjectLoader{
		project: &composetypes.Project{
			Services: composetypes.Services{
				"web": {Name: "web"},
			},
		},
	}
	up := &mockComposeUpRunner{}
	u := NewUpdater(up, lister, loader, NoopNotifier{}, false)

	err := u.HandleUpdate(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !up.called.Load() {
		t.Fatal("expected Up to be called")
	}

	expectedFiles := []string{"/opt/myapp/docker-compose.yml", "/opt/myapp/docker-compose.override.yml"}
	if len(loader.configFiles) != len(expectedFiles) {
		t.Fatalf("expected %d config files, got %d: %v", len(expectedFiles), len(loader.configFiles), loader.configFiles)
	}
	for i, expected := range expectedFiles {
		if loader.configFiles[i] != expected {
			t.Errorf("configFiles[%d] = %q, want %q", i, loader.configFiles[i], expected)
		}
	}
}

func TestHandleUpdate_SingleConfigFile(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml",
				},
			},
		},
	}

	loader := &mockProjectLoader{
		project: &composetypes.Project{
			Services: composetypes.Services{
				"web": {Name: "web"},
			},
		},
	}
	up := &mockComposeUpRunner{}
	u := NewUpdater(up, lister, loader, NoopNotifier{}, false)

	err := u.HandleUpdate(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(loader.configFiles) != 1 || loader.configFiles[0] != "/opt/myapp/docker-compose.yml" {
		t.Errorf("expected 1 config file, got %v", loader.configFiles)
	}
}

func TestHandleUpdate_NoConfigFiles(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
		},
	}

	loader := &mockProjectLoader{
		project: &composetypes.Project{
			Services: composetypes.Services{
				"web": {Name: "web"},
			},
		},
	}
	up := &mockComposeUpRunner{}
	u := NewUpdater(up, lister, loader, NoopNotifier{}, false)

	err := u.HandleUpdate(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(loader.configFiles) != 0 {
		t.Errorf("expected no config files, got %v", loader.configFiles)
	}
}

func TestFindComposeProjects_IncludeOnly_SkipsUnlabelled(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, true)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 0 {
		t.Fatalf("expected 0 projects without include label, got %d", len(projects))
	}
}

func TestFindComposeProjects_IncludeOnly_IncludesLabelled(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml",
					includeLabel:         "true",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, true)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(projects))
	}
	if projects[0].ProjectName != "myproject" {
		t.Errorf("expected project name %q, got %q", "myproject", projects[0].ProjectName)
	}
}

func TestFindComposeProjects_IncludeOnly_IgnoresExcludeLabel(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:     "myproject",
					api.WorkingDirLabel:  "/opt/myapp",
					api.ConfigFilesLabel: "/opt/myapp/docker-compose.yml",
					includeLabel:         "true",
					excludeLabel:         "true",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, true)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project (include overrides exclude), got %d", len(projects))
	}
}

func TestFindComposeProjects_TagMatch(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "latest")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(projects))
	}
}

func TestFindComposeProjects_TagMismatch(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:latest", "dev")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 0 {
		t.Fatalf("expected 0 projects for tag mismatch, got %d", len(projects))
	}
}

func TestFindComposeProjects_UntaggedMatchesLatest(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp",
				Labels: map[string]string{
					api.ProjectLabel:    "myproject",
					api.WorkingDirLabel: "/opt/myapp",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project (untagged=latest matches empty=latest), got %d", len(projects))
	}
}

func TestFindComposeProjects_TagFilterAcrossContainers(t *testing.T) {
	lister := &mockContainerLister{
		containers: []container.Summary{
			{
				Image: "myapp:dev",
				Labels: map[string]string{
					api.ProjectLabel:    "dev-project",
					api.WorkingDirLabel: "/opt/dev",
				},
			},
			{
				Image: "myapp:latest",
				Labels: map[string]string{
					api.ProjectLabel:    "prod-project",
					api.WorkingDirLabel: "/opt/prod",
				},
			},
		},
	}

	u := NewUpdater(nil, lister, nil, NoopNotifier{}, false)
	projects, err := u.findComposeProjects(context.Background(), "myapp:dev", "dev")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(projects))
	}
	if projects[0].ProjectName != "dev-project" {
		t.Errorf("expected dev-project, got %s", projects[0].ProjectName)
	}
}
