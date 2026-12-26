package updater

import (
	"context"
	"fmt"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
)

// WithKeepLabels copies the named labels from a service's containers to those that replace them.
func WithKeepLabels(names []string) Option {
	return func(o *options) { o.keepLabels = names }
}

// keptLabels returns the labels to keep for each service of project. A label
// that the service's containers disagree on is left out.
func (u *Updater) keptLabels(ctx context.Context, project string) (map[string]map[string]string, error) {
	if len(u.keepLabels) == 0 {
		return nil, nil
	}
	containers, err := u.dockerClient.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+project),
	})
	if err != nil {
		return nil, fmt.Errorf("listing containers of %s: %w", project, err)
	}
	kept := make(map[string]map[string]string)
	for _, c := range containers.Items {
		_, isJob := c.Labels[jobContainerLabel]
		if isJob || c.Labels[api.ProjectLabel] != project || c.Labels[api.OneoffLabel] == "True" {
			continue
		}
		service := c.Labels[api.ServiceLabel]
		labels, seen := kept[service]
		if !seen {
			labels = make(map[string]string)
			kept[service] = labels
		}
		for _, name := range u.keepLabels {
			value, ok := c.Labels[name]
			switch {
			case !seen && ok:
				labels[name] = value
			case seen && (!ok || labels[name] != value):
				delete(labels, name)
			}
		}
	}
	return kept, nil
}
