package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
)

func holdLock(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func lockedUpdater(dir string) (*Updater, *mockComposeUpRunner) {
	lister := &mockContainerLister{
		containers: []container.Summary{{
			Image: "myapp:latest",
			Labels: map[string]string{
				api.ProjectLabel:    "myproject",
				api.WorkingDirLabel: dir,
			},
		}},
	}
	loader := &mockProjectLoader{project: &composetypes.Project{Services: composetypes.Services{"web": {Name: "web"}}}}
	up := &mockComposeUpRunner{}
	return NewUpdater(up, lister, loader, NoopNotifier{}, false, WithDirLocking(true)), up
}

func TestLockDir_WaitsForRelease(t *testing.T) {
	dir := t.TempDir()
	held := holdLock(t, dir)

	done := make(chan error, 1)
	go func() {
		f, err := lockDir(context.Background(), dir, time.Minute)
		if err == nil {
			f.Close()
		}
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("lock acquired while held: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	held.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lock not acquired after release")
	}
}

func TestLockDir_ContextCancelled(t *testing.T) {
	dir := t.TempDir()
	holdLock(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := lockDir(ctx, dir, time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
}

func TestLockDir_Missing(t *testing.T) {
	f, err := lockDir(context.Background(), filepath.Join(t.TempDir(), "missing"), 0)
	if f != nil || err != nil {
		t.Fatalf("expected no lock and no error, got %v, %v", f, err)
	}
}

func TestLockDir_NotDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := lockDir(context.Background(), path, 0); err == nil {
		t.Fatal("expected error for non-directory")
	}
}

func TestHandleUpdate_LockHeldDuringUp(t *testing.T) {
	dir := t.TempDir()
	u, up := lockedUpdater(dir)
	up.onUp = func() {
		f, err := os.Open(dir)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("expected directory to be locked during up, got %v", err)
		}
	}
	if err := u.HandleUpdate(context.Background(), "myapp:latest", ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !up.called.Load() {
		t.Fatal("expected Up to be called")
	}
	holdLock(t, dir)
}

func TestHandleUpdate_LockMissingDir(t *testing.T) {
	u, up := lockedUpdater(filepath.Join(t.TempDir(), "missing"))
	if err := u.HandleUpdate(context.Background(), "myapp:latest", ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !up.called.Load() {
		t.Error("expected Up to be called without a lock")
	}
}

func TestLockDir_Timeout(t *testing.T) {
	dir := t.TempDir()
	holdLock(t, dir)
	for _, wait := range []time.Duration{0, 200 * time.Millisecond} {
		if _, err := lockDir(context.Background(), dir, wait); !errors.Is(err, errLocked) {
			t.Errorf("wait %s: expected errLocked, got %v", wait, err)
		}
	}
}

func TestRetryDeferred(t *testing.T) {
	dir := t.TempDir()
	held := holdLock(t, dir)
	u, up := lockedUpdater(dir)
	u.lockWait = 10 * time.Millisecond

	for range 2 {
		if err := u.HandleUpdate(context.Background(), "myapp", "latest"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if err := u.RetryDeferred(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if up.called.Load() {
		t.Fatal("Up called while the directory was locked")
	}
	if len(u.deferred) != 1 {
		t.Fatalf("got %d deferred updates, want 1", len(u.deferred))
	}

	held.Close()
	if err := u.RetryDeferred(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !up.called.Load() {
		t.Error("expected Up to be called once the lock was released")
	}
	if len(u.deferred) != 0 {
		t.Errorf("got %d deferred updates, want 0", len(u.deferred))
	}
}

func TestRetryDeferred_NotRunning(t *testing.T) {
	dir := t.TempDir()
	held := holdLock(t, dir)
	u, up := lockedUpdater(dir)
	u.lockWait = 0
	u.jobLister = mockJobLister{jobs: []Job{testJob("myproject", "cleanup", "myapp"), testJob("other", "cleanup", "myapp")}}
	if err := u.HandleUpdate(context.Background(), "myapp", "latest"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(up.pulled) != 1 || up.pulled[0].Name != "other" {
		t.Fatalf("expected only the unlocked project's jobs to be pulled, got %v", up.pulled)
	}

	u.dockerClient = &mockContainerLister{}
	held.Close()
	if err := u.RetryDeferred(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if up.called.Load() {
		t.Error("Up called for a stopped project")
	}
	if len(up.pulled) != 2 || up.pulled[1].Name != "myproject" {
		t.Errorf("expected the project's jobs to be pulled, got %v", up.pulled)
	}
}

type skipRecorder struct {
	NoopNotifier
	reasons []string
}

func (r *skipRecorder) NotifySkipped(_ context.Context, _, _, _, reason string) {
	r.reasons = append(r.reasons, reason)
}

func TestRetryDeferred_GivesUp(t *testing.T) {
	dir := t.TempDir()
	holdLock(t, dir)
	u, up := lockedUpdater(dir)
	u.lockWait = 0
	n := &skipRecorder{}
	u.notifier = n
	if err := u.HandleUpdate(context.Background(), "myapp", "latest"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for i := range maxLockRetries {
		if len(u.deferred) != 1 || len(n.reasons) != 0 {
			t.Fatalf("gave up after %d retries, want %d", i, maxLockRetries)
		}
		if err := u.RetryDeferred(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if len(u.deferred) != 0 || len(n.reasons) != 1 {
		t.Errorf("got %d deferred updates and skips %v, want 0 and 1", len(u.deferred), n.reasons)
	}
	if up.called.Load() {
		t.Error("Up called while the directory was locked")
	}
}
