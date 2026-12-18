package updater

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
)

type ImageTagger interface {
	ImageInspect(ctx context.Context, imageID string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImageTag(ctx context.Context, options client.ImageTagOptions) (client.ImageTagResult, error)
}

// WithRollback keeps each image an update replaces, tagged in repo. An empty repo keeps none.
func WithRollback(repo string, images ImageTagger) Option {
	return func(o *options) {
		o.rollbackRepo = repo
		o.images = images
	}
}

// rollbackRef matches the tag Drover looks for when rolling back.
func rollbackRef(repo, project, image string) string {
	hash := sha256.Sum256([]byte(image))
	return fmt.Sprintf("%s:%s.%x", repo, project, hash[:6])
}

// imageID returns the ID of a local image, or "" if it is missing or rollback images are not kept.
func (u *Updater) imageID(ctx context.Context, ref string) (string, error) {
	if u.rollbackRepo == "" {
		return "", nil
	}
	res, err := u.images.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspecting image %s: %w", ref, err)
	}
	return res.ID, nil
}

// pull pulls the images of project's services, keeping previous, the ID the updated image had before
// any project pulled it, if it was replaced.
func (u *Updater) pull(ctx context.Context, project *composetypes.Project, previous string) error {
	if err := u.composeService.Pull(ctx, project, api.PullOptions{}); err != nil {
		return err
	}
	if previous == "" {
		return nil
	}
	tagged := make(map[string]bool)
	for _, svc := range project.Services {
		if tagged[svc.Image] {
			continue
		}
		tagged[svc.Image] = true
		current, err := u.imageID(ctx, svc.Image)
		if err != nil {
			return err
		}
		if current == previous {
			continue
		}
		target := rollbackRef(u.rollbackRepo, project.Name, svc.Image)
		if _, err := u.images.ImageTag(ctx, client.ImageTagOptions{Source: previous, Target: target}); err != nil {
			return fmt.Errorf("keeping %s for rollback: %w", svc.Image, err)
		}
		slog.Info("kept replaced image", "project", project.Name, "image", svc.Image, "tag", target)
	}
	return nil
}
