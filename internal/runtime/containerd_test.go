// Tests for the containerd integration. A tiny fake containerd gRPC server is
// started on a temporary Unix socket, so the real client code is exercised
// without installing containerd.
package runtime

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	containersapi "github.com/containerd/containerd/api/services/containers/v1"
	namespacesapi "github.com/containerd/containerd/api/services/namespaces/v1"
	tasksapi "github.com/containerd/containerd/api/services/tasks/v1"
	versionapi "github.com/containerd/containerd/api/services/version/v1"
	tasktypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// versionService is a fake containerd Version API used by TestClientScope.
type versionService struct {
	versionapi.UnimplementedVersionServer
}

func (versionService) Version(context.Context, *emptypb.Empty) (*versionapi.VersionResponse, error) {
	return &versionapi.VersionResponse{Version: "2.1.4"}, nil
}

type containerService struct {
	containersapi.UnimplementedContainersServer
	items map[string]*containersapi.Container
}

func (s *containerService) List(context.Context, *containersapi.ListContainersRequest) (*containersapi.ListContainersResponse, error) {
	items := make([]*containersapi.Container, 0, len(s.items))
	for _, item := range s.items {
		items = append(items, item)
	}
	return &containersapi.ListContainersResponse{Containers: items}, nil
}

func (s *containerService) Get(_ context.Context, request *containersapi.GetContainerRequest) (*containersapi.GetContainerResponse, error) {
	item, exists := s.items[request.ID]
	if !exists {
		return nil, status.Error(codes.NotFound, "container missing")
	}
	return &containersapi.GetContainerResponse{Container: item}, nil
}

type taskService struct {
	tasksapi.UnimplementedTasksServer
}

func (taskService) Get(context.Context, *tasksapi.GetRequest) (*tasksapi.GetResponse, error) {
	return nil, status.Error(codes.NotFound, "container has no task")
}

// cancelledStartTasks simulates a task whose start request is cancelled after
// creation, recording the namespace used to clean it up.
type cancelledStartTasks struct {
	tasksapi.UnimplementedTasksServer
	created atomic.Bool
	cancel  context.CancelFunc
	deleted chan string
}

func (s *cancelledStartTasks) Get(_ context.Context, request *tasksapi.GetRequest) (*tasksapi.GetResponse, error) {
	if !s.created.Load() {
		return nil, status.Error(codes.NotFound, "container has no task")
	}
	return &tasksapi.GetResponse{Process: &tasktypes.Process{
		ContainerID: request.ContainerID, Status: tasktypes.Status_STOPPED, ExitedAt: timestamppb.Now(),
	}}, nil
}

func (s *cancelledStartTasks) Create(_ context.Context, request *tasksapi.CreateTaskRequest) (*tasksapi.CreateTaskResponse, error) {
	s.created.Store(true)
	return &tasksapi.CreateTaskResponse{ContainerID: request.ContainerID}, nil
}

func (s *cancelledStartTasks) Start(context.Context, *tasksapi.StartRequest) (*tasksapi.StartResponse, error) {
	s.cancel()
	return nil, status.Error(codes.Canceled, "start was cancelled")
}

func (s *cancelledStartTasks) Delete(ctx context.Context, request *tasksapi.DeleteTaskRequest) (*tasksapi.DeleteResponse, error) {
	values := metadata.ValueFromIncomingContext(ctx, "containerd-namespace")
	if len(values) != 1 {
		return nil, status.Error(codes.InvalidArgument, "missing namespace")
	}
	s.deleted <- values[0]
	return &tasksapi.DeleteResponse{ID: request.ContainerID, ExitedAt: timestamppb.Now()}, nil
}

type testNamespaces struct {
	namespacesapi.UnimplementedNamespacesServer
}

func (testNamespaces) Get(_ context.Context, request *namespacesapi.GetNamespaceRequest) (*namespacesapi.GetNamespaceResponse, error) {
	return &namespacesapi.GetNamespaceResponse{Namespace: &namespacesapi.Namespace{Name: request.Name}}, nil
}

func TestCancelledStartCleansUpInOriginalNamespace(t *testing.T) {
	directory := t.TempDir()
	socket := filepath.Join(directory, "runtime.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(namespaces.WithNamespace(context.Background(), "storage-test"))
	defer cancel()
	tasks := &cancelledStartTasks{cancel: cancel, deleted: make(chan string, 1)}
	server := grpc.NewServer()
	containersapi.RegisterContainersServer(server, &containerService{items: map[string]*containersapi.Container{
		"demo": {ID: "demo", Labels: map[string]string{ownerLabel: "true"}, Runtime: &containersapi.Container_Runtime{Name: "test"}},
	}})
	tasksapi.RegisterTasksServer(server, tasks)
	namespacesapi.RegisterNamespacesServer(server, testNamespaces{})
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		if err := <-done; err != nil {
			t.Errorf("test server: %v", err)
		}
	})
	engine, err := New(Config{Socket: socket, LogDirectory: directory, StateDirectory: directory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := engine.Start(ctx, "demo"); err == nil || strings.Contains(err.Error(), "cleanup also failed") {
		t.Fatalf("cancelled start did not clean up successfully: %v", err)
	}
	select {
	case namespace := <-tasks.deleted:
		if namespace != "storage-test" {
			t.Fatalf("cleanup used namespace %q, want storage-test", namespace)
		}
	default:
		t.Fatal("cancelled start did not delete the created task")
	}
}

// This is a protocol test, not a workload simulation: it exercises the real
// containerd Go client over a Unix socket, including namespace metadata.
func TestClientScope(t *testing.T) {
	directory := t.TempDir()
	socket := filepath.Join(directory, "runtime.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		md, exists := metadata.FromIncomingContext(ctx)
		values := md.Get("containerd-namespace")
		if !exists || len(values) != 1 || values[0] != Namespace {
			return nil, status.Error(codes.PermissionDenied, "wrong namespace")
		}
		return next(ctx, request)
	}))
	versionapi.RegisterVersionServer(server, versionService{})
	containersapi.RegisterContainersServer(server, &containerService{items: map[string]*containersapi.Container{
		"demo":    {ID: "demo", Image: "busybox", Labels: map[string]string{ownerLabel: "true"}},
		"foreign": {ID: "foreign", Image: "other-tool", Labels: map[string]string{}},
	}})
	tasksapi.RegisterTasksServer(server, taskService{})
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		if err := <-done; err != nil {
			t.Errorf("test server: %v", err)
		}
	})
	engine, err := New(Config{Socket: socket, LogDirectory: directory, StateDirectory: directory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	version, err := engine.Version(ctx)
	if err != nil || version != "2.1.4" {
		t.Fatalf("version=%s error=%v", version, err)
	}
	items, err := engine.List(ctx)
	if err != nil || len(items) != 1 || items[0].ID != "demo" || items[0].Status != "created" {
		t.Fatalf("inventory=%+v error=%v", items, err)
	}
	if err := engine.Start(ctx, "foreign"); !errdefs.IsPermissionDenied(err) {
		t.Fatalf("foreign container accepted: %v", err)
	}
	if _, err := engine.Logs(ctx, "../escape"); !errdefs.IsInvalidArgument(err) {
		t.Fatalf("path traversal accepted: %v", err)
	}
	if _, err := engine.Logs(ctx, "demo"); !errdefs.IsNotFound(err) {
		t.Fatalf("missing log returned success: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "demo.log"), []byte(strings.Repeat("x", maxLogBytes*2)), 0600); err != nil {
		t.Fatal(err)
	}
	logs, err := engine.Logs(ctx, "demo")
	if err != nil || len(logs) != maxLogBytes {
		t.Fatalf("bounded log length=%d error=%v", len(logs), err)
	}
	chunk, err := engine.LogsFrom(ctx, "demo", 0, "")
	if err != nil || len(chunk.Data) != maxLogBytes || chunk.NextOffset != maxLogBytes || chunk.Truncated {
		t.Fatalf("first log chunk=%+v error=%v", chunk, err)
	}
	chunk, err = engine.LogsFrom(ctx, "demo", maxLogBytes, "")
	if err != nil || len(chunk.Data) != maxLogBytes || chunk.NextOffset != maxLogBytes*2 {
		t.Fatalf("second log chunk=%+v error=%v", chunk, err)
	}
	chunk, err = engine.LogsFrom(ctx, "demo", maxLogBytes*3, "")
	if err != nil || !chunk.Truncated || chunk.NextOffset != maxLogBytes*2 {
		t.Fatalf("truncated log offset=%+v error=%v", chunk, err)
	}
	if err := os.WriteFile(filepath.Join(directory, "demo.log"), []byte("small"), 0600); err != nil {
		t.Fatal(err)
	}
	chunk, err = engine.LogsFrom(ctx, "demo", maxLogBytes*3, "")
	if err != nil || !chunk.Truncated || chunk.Data != "small" || chunk.NextOffset != 5 {
		t.Fatalf("replaced log offset=%+v error=%v", chunk, err)
	}
	// A stale offset can be smaller than the regrown file. Generation, not
	// size alone, must detect rotation and return an explicitly marked tail.
	before, err := engine.LogsFrom(ctx, "demo", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	engine.logMaxBytes = 4
	if err := engine.rotateLogs(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine.logPath("demo"), []byte("fresh-growth"), 0600); err != nil {
		t.Fatal(err)
	}
	chunk, err = engine.LogsFrom(ctx, "demo", 2, before.Generation)
	if err != nil || !chunk.Truncated || chunk.Generation == before.Generation || chunk.Data != "mallfresh-growth" || chunk.NextOffset != 12 {
		t.Fatalf("rotation cursor=%+v error=%v", chunk, err)
	}
	// Current-generation cursors resume without duplicating the archived tail.
	next, err := engine.LogsFrom(ctx, "demo", chunk.NextOffset, chunk.Generation)
	if err != nil || next.Truncated || next.Data != "" || next.Generation != chunk.Generation {
		t.Fatalf("resume cursor=%+v error=%v", next, err)
	}
}

// TestUnavailableRuntimeAndValidation checks the error when containerd is not
// running, and the name/image/argument validation rules of ValidateCreate.
func TestUnavailableRuntimeAndValidation(t *testing.T) {
	engine, err := New(Config{Socket: filepath.Join(t.TempDir(), "missing.sock"), LogDirectory: t.TempDir(), StateDirectory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := engine.Version(ctx); err == nil {
		t.Fatal("missing runtime reported available")
	}
	for _, request := range []CreateRequest{
		{ID: "../escape", Image: "busybox"},
		{ID: "Uppercase", Image: "busybox"},
		{ID: "demo"},
		{ID: strings.Repeat("a", 64), Image: "busybox"},
		{ID: "demo", Image: "busybox", Args: []string{strings.Repeat("a", 4097)}},
	} {
		if err := ValidateCreate(request); err == nil {
			t.Fatalf("invalid request accepted: %+v", request)
		}
	}
	if err := ValidateCreate(CreateRequest{ID: "demo-1", Image: "docker.io/library/busybox:1.37"}); err != nil {
		t.Fatal(err)
	}
	for _, reference := range []string{"", " busybox:latest", "bad\nimage", strings.Repeat("x", maxImageBytes+1)} {
		if err := ValidateImageReference(reference); !errdefs.IsInvalidArgument(err) {
			t.Errorf("invalid image reference %q returned %v", reference, err)
		}
	}
	if err := ValidateImageReference("docker.io/library/busybox:1.37"); err != nil {
		t.Errorf("valid image reference rejected: %v", err)
	}
}
