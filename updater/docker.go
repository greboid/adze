package updater

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/config"
	cliflags "github.com/docker/cli/cli/flags"
	"github.com/docker/compose/v5/cmd/display"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/moby/moby/client"
)

// newSlogWriter returns an io.Writer that logs each line via slog.Debug in a background goroutine.
func newSlogWriter(stream string) io.Writer {
	r, w := io.Pipe()
	go func() {
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			if line := scanner.Text(); line != "" {
				slog.Debug(line, "stream", stream)
			}
		}
	}()
	return w
}

// NewFromEnv connects to docker using the standard environment variables and docker config,
// and returns a compose or swarm updater depending on how the daemon is configured.
func NewFromEnv(ctx context.Context, notifier Notifier, includeOnly bool, rollbackRepo string, opts ...Option) (ImageUpdater, error) {
	clientOpts := cliflags.NewClientOptions()
	if fi, err := os.Stat(config.Dir()); err == nil && fi.IsDir() {
		clientOpts.ConfigDir = config.Dir()
	}

	dockerCli, err := command.NewDockerCli(
		command.WithOutputStream(newSlogWriter("stdout")),
		command.WithErrorStream(newSlogWriter("stderr")),
	)
	if err != nil {
		return nil, fmt.Errorf("creating docker cli: %w", err)
	}
	if err := dockerCli.Initialize(clientOpts); err != nil {
		return nil, fmt.Errorf("initializing docker cli: %w", err)
	}
	composeService, err := compose.NewComposeService(dockerCli, compose.WithEventProcessor(display.Plain(dockerCli.Err())))
	if err != nil {
		return nil, fmt.Errorf("creating compose service: %w", err)
	}

	dockerClient, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}

	opts = append(opts, WithRollback(rollbackRepo, dockerClient))
	return New(ctx, dockerClient, composeService, notifier, includeOnly, opts...)
}

// New returns a swarm updater if the docker daemon is a swarm manager, or a compose updater otherwise.
func New(ctx context.Context, dockerClient *client.Client, composeService ComposeRunner, notifier Notifier, includeOnly bool, opts ...Option) (ImageUpdater, error) {
	result, err := dockerClient.Info(ctx, client.InfoOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting docker info: %w", err)
	}

	mode := "exclude"
	if includeOnly {
		mode = "include"
	}

	if result.Info.Swarm.LocalNodeState == "active" {
		if result.Info.Swarm.ControlAvailable {
			slog.Info("configuration", "docker", "swarm", "selection", mode)
			return NewSwarmUpdater(dockerClient, dockerClient, notifier, includeOnly), nil
		}
		return nil, fmt.Errorf("this node is a swarm worker, adze must run on a swarm manager")
	}

	if self, ok := DetectSelf(ctx, dockerClient); ok {
		slog.Info("running as compose service", "project", self.Project, "service", self.Service)
		opts = append(opts, WithSelf(self))
	}

	slog.Info("configuration", "docker", "compose", "selection", mode, "lock_dirs", newOptions(opts).lockDirs, "rollback_repo", newOptions(opts).rollbackRepo)
	opts = append(opts, WithJobLister(EngineJobLister{engine: dockerClient}))
	return NewUpdater(composeService, dockerClient, ComposeProjectLoader{}, notifier, includeOnly, opts...), nil
}
