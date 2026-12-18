package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const jobsAPI = "org.mobyproject.extension.jobs.api.v0."

const jobContainerLabel = "com.docker.job.id"

type Job struct {
	Name   string
	Image  string
	Labels map[string]string
}

type JobLister interface {
	ListJobs(ctx context.Context) ([]Job, error)
}

type engineDialer interface {
	Dialer() func(context.Context) (net.Conn, error)
}

type EngineJobLister struct {
	engine engineDialer
}

func (l EngineJobLister) ListJobs(ctx context.Context) ([]Job, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	request, err := newJobsMessage("ListRequest")
	if err != nil {
		return nil, err
	}
	reply, err := newJobsMessage("ListReply")
	if err != nil {
		return nil, err
	}

	dial := l.engine.Dialer()
	conn, err := grpc.NewClient("passthrough:///docker",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) }),
	)
	if err != nil {
		return nil, fmt.Errorf("creating jobs client: %w", err)
	}
	defer conn.Close()

	if err := conn.Invoke(ctx, "/"+jobsAPI+"Jobs/List", request, reply); err != nil {
		if jobsUnsupported(err) {
			slog.Debug("engine does not support jobs", "error", err)
			return nil, nil
		}
		return nil, err
	}
	return parseJobs(reply)
}

func jobsUnsupported(err error) bool {
	s := status.Convert(err)
	return s.Code() == codes.Unimplemented ||
		s.Code() == codes.Unavailable && strings.Contains(s.Message(), "looked like an HTTP/1.1 header")
}

func newJobsMessage(name protoreflect.FullName) (proto.Message, error) {
	mt, err := protoregistry.GlobalTypes.FindMessageByName(jobsAPI + name)
	if err != nil {
		return nil, fmt.Errorf("finding jobs API message %s: %w", name, err)
	}
	return mt.New().Interface(), nil
}

func parseJobs(reply proto.Message) ([]Job, error) {
	raw, err := protojson.Marshal(reply)
	if err != nil {
		return nil, fmt.Errorf("decoding jobs: %w", err)
	}
	var list struct {
		Jobs []struct {
			Name string
			Spec struct {
				ContainerSpec []byte
			}
		}
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decoding jobs: %w", err)
	}

	var jobs []Job
	for _, j := range list.Jobs {
		var spec container.CreateRequest
		if err := json.Unmarshal(j.Spec.ContainerSpec, &spec); err != nil {
			return nil, fmt.Errorf("decoding container spec of job %s: %w", j.Name, err)
		}
		if spec.Config != nil {
			jobs = append(jobs, Job{Name: j.Name, Image: spec.Config.Image, Labels: spec.Config.Labels})
		}
	}
	return jobs, nil
}

func (u *Updater) findJobProjects(ctx context.Context, image string, tag string) ([]*composetypes.Project, error) {
	if u.jobLister == nil {
		return nil, nil
	}
	jobs, err := u.jobLister.ListJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing jobs: %w", err)
	}

	seen := make(map[string]*composetypes.Project)
	var projects []*composetypes.Project
	for _, job := range jobs {
		if !u.matches(image, tag, job.Image, job.Labels, "job", job.Name) {
			continue
		}
		projectName := job.Labels[api.ProjectLabel]
		serviceName := job.Labels[api.ServiceLabel]
		if projectName == "" || serviceName == "" {
			slog.Debug("skipping job, missing compose labels", "job", job.Name)
			continue
		}
		proj, ok := seen[projectName]
		if !ok {
			proj = &composetypes.Project{
				Name:       projectName,
				WorkingDir: job.Labels[api.WorkingDirLabel],
				Services:   composetypes.Services{},
			}
			seen[projectName] = proj
			projects = append(projects, proj)
		}
		proj.Services[serviceName] = composetypes.ServiceConfig{
			Name:  serviceName,
			Image: job.Image,
		}
	}
	return projects, nil
}

func (u *Updater) updateJobs(ctx context.Context, image string, tag string, updated map[string]bool) (found bool, errs []error) {
	projects, err := u.findJobProjects(ctx, image, tag)
	if err != nil {
		return false, []error{err}
	}
	for _, proj := range projects {
		if updated[proj.Name] {
			continue
		}
		jobs := proj.ServiceNames()
		slog.Info("pulling image for jobs", "project", proj.Name, "jobs", jobs, "image", image, "tag", tag)
		u.notifier.NotifyPending(ctx, image, proj.Name, proj.WorkingDir)
		err := u.composeService.Pull(ctx, proj, api.PullOptions{})
		u.notifier.NotifyResult(ctx, image, proj.Name, proj.WorkingDir, err)
		if err != nil {
			slog.Error("failed to pull image for jobs", "project", proj.Name, "jobs", jobs, "image", image, "tag", tag, "error", err)
			errs = append(errs, &ProjectUpdateError{Project: proj.Name, Err: fmt.Errorf("pulling image for jobs: %w", err)})
			continue
		}
		slog.Info("pulled image for jobs", "project", proj.Name, "jobs", jobs, "image", image, "tag", tag)
	}
	return len(projects) > 0, errs
}
