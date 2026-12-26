package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const excludeLabel = "com.greboid.adze.excluded"
const includeLabel = "com.greboid.adze.included"

const lockWait = time.Minute
const maxLockRetries = 10

var errNotRunning = errors.New("stopped before it could be updated")

func NewUpdater(composeService ComposeRunner, dockerClient ContainerLister, projectLoader ProjectLoader, notifier Notifier, includeOnly bool, opts ...Option) *Updater {
	o := newOptions(opts)
	return &Updater{
		lockDirs:       o.lockDirs,
		lockWait:       lockWait,
		composeService: composeService,
		dockerClient:   dockerClient,
		projectLoader:  projectLoader,
		notifier:       notifier,
		includeOnly:    includeOnly,
		self:           o.self,
		jobLister:      o.jobLister,
		rollbackRepo:   o.rollbackRepo,
		images:         o.images,
		keepLabels:     o.keepLabels,
	}
}

func (u *Updater) HandleUpdate(ctx context.Context, image string, tag string) error {
	projects, err := u.findComposeProjects(ctx, image, tag)
	if err != nil {
		return fmt.Errorf("finding compose projects: %w", err)
	}

	// Read once, as projects sharing the image would otherwise see it already replaced.
	previous, err := u.imageID(ctx, normalizeImage(image)+":"+normalizeTag(tag))
	if err != nil {
		return err
	}

	updated := make(map[string]bool)
	var errs []error
	for _, proj := range projects {
		if !proj.OnlySelf {
			slog.Info("updating compose project", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag, "config", proj.ConfigFiles)
			u.notifier.NotifyPending(ctx, image, proj.ProjectName, proj.WorkingDir)
			upd := projectUpdate{ctx: ctx, project: proj, image: image, tag: tag, previous: previous}
			wait := u.lockWait
			if slices.ContainsFunc(u.deferred, func(d projectUpdate) bool { return d.project.WorkingDir == proj.WorkingDir }) {
				wait = 0
			}
			if i := slices.IndexFunc(u.deferred, upd.replaces); i >= 0 {
				// The image may have been pulled for another project since.
				upd.previous = u.deferred[i].previous
				u.deferred = slices.Delete(u.deferred, i, i+1)
			}
			err := u.applyUpdate(upd, wait)
			updated[proj.ProjectName] = !errors.Is(err, errNotRunning)
			switch {
			case errors.Is(err, errLocked):
				slog.Warn("project directory is locked, will retry later", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag)
				u.deferred = append(u.deferred, upd)
			case err != nil && !errors.Is(err, errNotRunning):
				errs = append(errs, &ProjectUpdateError{Project: proj.ProjectName, Err: err})
			}
		}
		if proj.SelfOutdated {
			slog.Warn("adze cannot update its own container, update it manually", "project", proj.ProjectName, "service", u.self.Service, "dir", proj.WorkingDir, "image", image, "tag", tag)
			u.notifier.NotifySkipped(ctx, image, proj.ProjectName, proj.WorkingDir, fmt.Sprintf("service %s is adze itself and must be updated manually", u.self.Service))
		}
	}

	foundJobs, jobErrs := u.updateJobs(ctx, image, tag, previous, func(project string) bool { return updated[project] })
	errs = append(errs, jobErrs...)

	if len(errs) > 0 {
		return &UpdateErrors{Errors: errs}
	}
	if len(projects) == 0 && !foundJobs {
		slog.Info("no compose projects found", "image", image, "tag", tag)
	}
	return nil
}

func (u *Updater) RetryDeferred() error {
	deferred := u.deferred
	u.deferred = nil
	var errs []error
	for _, upd := range deferred {
		name := upd.project.ProjectName
		err := u.applyUpdate(upd, 0)
		switch {
		case errors.Is(err, errLocked):
			upd.retries++
			if upd.retries >= maxLockRetries {
				reason := fmt.Sprintf("project directory still locked after %d retries", upd.retries)
				slog.Warn("skipped compose project", "project", name, "dir", upd.project.WorkingDir, "image", upd.image, "tag", upd.tag, "reason", reason)
				u.notifier.NotifySkipped(upd.ctx, upd.image, name, upd.project.WorkingDir, reason)
				continue
			}
			slog.Debug("project directory is still locked", "project", name, "dir", upd.project.WorkingDir, "image", upd.image, "tag", upd.tag, "retries", upd.retries)
			u.deferred = append(u.deferred, upd)
		case errors.Is(err, errNotRunning):
			_, jobErrs := u.updateJobs(upd.ctx, upd.image, upd.tag, upd.previous, func(project string) bool { return project != name })
			errs = append(errs, jobErrs...)
		case err != nil:
			errs = append(errs, &ProjectUpdateError{Project: name, Err: err})
		}
	}
	if len(errs) > 0 {
		return &UpdateErrors{Errors: errs}
	}
	return nil
}

// applyUpdate leaves reporting errLocked to the caller.
func (u *Updater) applyUpdate(upd projectUpdate, wait time.Duration) error {
	ctx, proj, image, tag := upd.ctx, upd.project, upd.image, upd.tag
	err := u.updateProject(ctx, proj, image, tag, upd.previous, wait)
	switch {
	case errors.Is(err, errLocked):
	case errors.Is(err, errNotRunning):
		slog.Info("skipped compose project", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag, "reason", err)
		u.notifier.NotifySkipped(ctx, image, proj.ProjectName, proj.WorkingDir, err.Error())
	case err != nil:
		slog.Error("failed to update project", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag, "error", err)
		u.notifier.NotifyResult(ctx, image, proj.ProjectName, proj.WorkingDir, err)
	default:
		slog.Info("updated compose project", "project", proj.ProjectName, "dir", proj.WorkingDir, "image", image, "tag", tag)
		u.notifier.NotifyResult(ctx, image, proj.ProjectName, proj.WorkingDir, nil)
	}
	return err
}

func (u *Updater) runUp(ctx context.Context, projectName string, workingDir string, configFiles []string, image string, tag string, previous string) error {
	project, err := u.projectLoader.LoadProject(ctx, workingDir, configFiles)
	if err != nil {
		return fmt.Errorf("loading project: %w", err)
	}

	if u.self != nil && projectName == u.self.Project {
		project = project.WithServicesDisabled(u.self.Service)
	}

	slog.Debug("loaded compose project", "project", project.Name, "services", len(project.Services))

	kept, err := u.keptLabels(ctx, projectName)
	if err != nil {
		return err
	}

	// Other services keep their images, which may have been rolled back.
	pull := &composetypes.Project{
		Name:        projectName,
		WorkingDir:  project.WorkingDir,
		Environment: project.Environment,
		Services:    composetypes.Services{},
	}
	for name, svc := range project.Services {
		if sameImage(image, tag, svc.Image) {
			svc.PullPolicy = composetypes.PullPolicyAlways
			pull.Services[name] = svc
			svc.PullPolicy = composetypes.PullPolicyMissing
		}
		svc.CustomLabels = composetypes.Labels{}
		maps.Copy(svc.CustomLabels, kept[name])
		maps.Copy(svc.CustomLabels, composetypes.Labels{
			api.ProjectLabel:     project.Name,
			api.ServiceLabel:     name,
			api.VersionLabel:     api.ComposeVersion,
			api.WorkingDirLabel:  project.WorkingDir,
			api.ConfigFilesLabel: strings.Join(project.ComposeFiles, ","),
			api.OneoffLabel:      "False",
		})
		project.Services[name] = svc
	}

	if len(pull.Services) > 0 {
		if err := u.pull(ctx, pull, previous); err != nil {
			return fmt.Errorf("pulling images: %w", err)
		}
	}

	project.DisabledJobs = project.AllJobs()
	project.Jobs = nil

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
		if _, isJob := c.Labels[jobContainerLabel]; isJob {
			slog.Debug("skipping container, belongs to a job", "container", c.Names)
			continue
		}
		if !u.matches(image, tag, u.imageRef(ctx, c), c.Labels, "container", c.Names) {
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

func (u *Updater) matches(image string, tag string, candidate string, labels map[string]string, kind string, name any) bool {
	if normalizeImage(candidate) != normalizeImage(image) {
		slog.Debug("skipping "+kind+", image mismatch", kind, name, kind+"_image", normalizeImage(candidate), "target_image", normalizeImage(image))
		return false
	}
	if normalizeTag(extractImageTag(candidate)) != normalizeTag(tag) {
		slog.Debug("skipping "+kind+", tag mismatch", kind, name, kind+"_tag", normalizeTag(extractImageTag(candidate)), "target_tag", normalizeTag(tag))
		return false
	}
	if u.includeOnly {
		if _, included := labels[includeLabel]; !included {
			slog.Debug("skipping "+kind+", not included", kind, name)
			return false
		}
	} else if _, excluded := labels[excludeLabel]; excluded {
		slog.Debug("skipping "+kind+", excluded", kind, name)
		return false
	}
	return true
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

func (u *Updater) updateProject(ctx context.Context, proj ComposeProject, image string, tag string, previous string, wait time.Duration) error {
	var files []string
	if proj.ConfigFiles != "" {
		files = strings.Split(proj.ConfigFiles, ",")
	}

	if u.lockDirs {
		lock, err := lockDir(ctx, proj.WorkingDir, wait)
		if err != nil {
			return fmt.Errorf("locking %s: %w", proj.WorkingDir, err)
		}
		if lock == nil {
			slog.Warn("project directory not found, updating without lock", "project", proj.ProjectName, "dir", proj.WorkingDir)
		} else {
			defer lock.Close()
		}
	}

	// It may have been stopped or moved to another host while waiting for the lock.
	running, err := u.findComposeProjects(ctx, image, tag)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(running, func(p ComposeProject) bool { return p.ProjectName == proj.ProjectName && !p.OnlySelf }) {
		return errNotRunning
	}

	if err := u.runUp(ctx, proj.ProjectName, proj.WorkingDir, files, image, tag, previous); err != nil {
		return fmt.Errorf("up failed: %w", err)
	}

	return nil
}
