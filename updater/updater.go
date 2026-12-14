package updater

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const excludeLabel = "com.greboid.adze.excluded"
const includeLabel = "com.greboid.adze.included"

func NewUpdater(composeService ComposeUpRunner, dockerClient ContainerLister, projectLoader ProjectLoader, notifier Notifier, includeOnly bool, opts ...Option) *Updater {
	o := newOptions(opts)
	return &Updater{
		lockDirs:       o.lockDirs,
		composeService: composeService,
		dockerClient:   dockerClient,
		projectLoader:  projectLoader,
		notifier:       notifier,
		includeOnly:    includeOnly,
		self:           o.self,
	}
}

func (u *Updater) HandleUpdate(ctx context.Context, image string, tag string) error {
	projects, err := u.findComposeProjects(ctx, image, tag)
	if err != nil {
		return fmt.Errorf("finding compose projects: %w", err)
	}

	if len(projects) == 0 {
		slog.Info("no compose projects found", "image", image, "tag", tag)
		return nil
	}

	var errs []error
	for _, proj := range projects {
		if !proj.OnlySelf {
			slog.Info("updating compose project", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag, "config", proj.ConfigFiles)
			u.notifier.NotifyPending(ctx, image, proj.ProjectName, proj.WorkingDir)
			if err := u.updateProject(ctx, proj, image, tag); err != nil {
				slog.Error("failed to update project", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag, "error", err)
				u.notifier.NotifyResult(ctx, image, proj.ProjectName, proj.WorkingDir, err)
				errs = append(errs, &ProjectUpdateError{Project: proj.ProjectName, Err: err})
			} else {
				slog.Info("updated compose project", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag)
				u.notifier.NotifyResult(ctx, image, proj.ProjectName, proj.WorkingDir, nil)
			}
		}
		if proj.SelfOutdated {
			slog.Warn("adze cannot update its own container, update it manually", "project", proj.ProjectName, "service", u.self.Service, "dir", proj.WorkingDir, "image", image, "tag", tag)
			u.notifier.NotifySkipped(ctx, image, proj.ProjectName, proj.WorkingDir, fmt.Sprintf("service %s is adze itself and must be updated manually", u.self.Service))
		}
	}
	if len(errs) > 0 {
		return &UpdateErrors{Errors: errs}
	}
	return nil
}

func (u *Updater) runUp(ctx context.Context, projectName string, workingDir string, configFiles []string) error {
	project, err := u.projectLoader.LoadProject(ctx, workingDir, configFiles)
	if err != nil {
		return fmt.Errorf("loading project: %w", err)
	}

	if u.self != nil && projectName == u.self.Project {
		project = project.WithServicesDisabled(u.self.Service)
	}

	slog.Debug("loaded compose project", "project", project.Name, "services", len(project.Services))

	for name, svc := range project.Services {
		svc.PullPolicy = "always"
		svc.CustomLabels = composetypes.Labels{
			api.ProjectLabel:     project.Name,
			api.ServiceLabel:     name,
			api.VersionLabel:     api.ComposeVersion,
			api.WorkingDirLabel:  project.WorkingDir,
			api.ConfigFilesLabel: strings.Join(project.ComposeFiles, ","),
			api.OneoffLabel:      "False",
		}
		project.Services[name] = svc
	}

	err = u.composeService.Up(ctx, project, api.UpOptions{
		Create: api.CreateOptions{
			RemoveOrphans: true,
		},
		Start: api.StartOptions{
			Project: project,
			Wait:    true,
		},
	})
	if err != nil {
		return fmt.Errorf("running compose up: %w", err)
	}

	return nil
}

func (u *Updater) findComposeProjects(ctx context.Context, image string, tag string) ([]ComposeProject, error) {
	containers, err := u.dockerClient.ContainerList(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("status", "running"),
	})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	seen := make(map[string]int)
	var projects []ComposeProject

	for _, c := range containers.Items {
		c.Image = u.imageRef(ctx, c)
		if normalizeImage(c.Image) != normalizeImage(image) {
			slog.Debug("skipping container, image mismatch", "container", c.Names, "container_image", normalizeImage(c.Image), "target_image", normalizeImage(image))
			continue
		}
		if normalizeTag(extractImageTag(c.Image)) != normalizeTag(tag) {
			slog.Debug("skipping container, tag mismatch", "container", c.Names, "container_tag", normalizeTag(extractImageTag(c.Image)), "target_tag", normalizeTag(tag))
			continue
		}
		if u.includeOnly {
			if _, included := c.Labels[includeLabel]; !included {
				slog.Debug("skipping container, not included", "container", c.Names)
				continue
			}
		} else if _, excluded := c.Labels[excludeLabel]; excluded {
			slog.Debug("skipping container, excluded", "container", c.Names)
			continue
		}
		workingDir := c.Labels[api.WorkingDirLabel]
		configFiles := c.Labels[api.ConfigFilesLabel]
		projectName := c.Labels[api.ProjectLabel]

		if workingDir == "" || projectName == "" {
			slog.Debug("skipping container, missing compose labels", "container", c.Names, "project", projectName, "dir", workingDir)
			continue
		}

		isSelf := u.self != nil && projectName == u.self.Project && c.Labels[api.ServiceLabel] == u.self.Service

		idx, ok := seen[projectName]
		if !ok {
			idx = len(projects)
			seen[projectName] = idx
			projects = append(projects, ComposeProject{
				WorkingDir:  workingDir,
				ConfigFiles: configFiles,
				ProjectName: projectName,
				OnlySelf:    true,
			})
		}
		if isSelf {
			projects[idx].SelfOutdated = true
		} else {
			projects[idx].OnlySelf = false
		}
	}

	return projects, nil
}

func (u *Updater) imageRef(ctx context.Context, c container.Summary) string {
	if !strings.HasPrefix(c.Image, "sha256:") {
		return c.Image
	}
	res, err := u.dockerClient.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil {
		slog.Warn("failed to look up container image", "container", c.Names, "error", err)
		return c.Image
	}
	if res.Container.Config == nil || res.Container.Config.Image == "" {
		return c.Image
	}
	return res.Container.Config.Image
}

func (u *Updater) updateProject(ctx context.Context, proj ComposeProject, image string, tag string) error {
	var files []string
	if proj.ConfigFiles != "" {
		files = strings.Split(proj.ConfigFiles, ",")
	}

	if u.lockDirs {
		lock, err := lockDir(ctx, proj.WorkingDir)
		if err != nil {
			return fmt.Errorf("locking %s: %w", proj.WorkingDir, err)
		}
		if lock == nil {
			slog.Warn("project directory not found, updating without lock", "project", proj.ProjectName, "dir", proj.WorkingDir)
		} else {
			defer lock.Close()
		}
	}

	if err := u.runUp(ctx, proj.ProjectName, proj.WorkingDir, files); err != nil {
		return fmt.Errorf("up failed: %w", err)
	}

	return nil
}
