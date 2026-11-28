// Image pruning tests use a private fake containerd gRPC service; no host
// images, tasks or snapshots are modified.
package runtime

import (
	"context"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	containersapi "github.com/containerd/containerd/api/services/containers/v1"
	imagesapi "github.com/containerd/containerd/api/services/images/v1"
	typesapi "github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestPruneCandidates(t *testing.T) {
	used := digest.FromString("used")
	unused := digest.FromString("unused")
	image := func(name string, target digest.Digest, managed bool) images.Image {
		result := images.Image{Name: name, Target: ocispec.Descriptor{Digest: target}}
		if managed {
			result.Labels = map[string]string{imageOwnerLabel: "true"}
		}
		return result
	}
	all := []images.Image{
		image("unused-z", unused, true), image("used", used, false),
		image("used-alias", used, true), image("foreign", unused, false),
		image("unused-a", unused, true),
	}
	candidates, err := pruneCandidates(all, []string{"used", ""})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, candidate := range candidates {
		names = append(names, candidate.Name)
	}
	if !reflect.DeepEqual(names, []string{"unused-a", "unused-z"}) {
		t.Fatalf("unsafe candidates: %v", names)
	}
	if _, err := pruneCandidates(all, []string{"missing"}); err == nil {
		t.Fatal("unresolved container reference must stop pruning")
	}
	if _, err := pruneCandidates([]images.Image{image("bad", "", true)}, nil); err == nil {
		t.Fatal("managed image without a digest must stop pruning")
	}
}

type pruneImageService struct {
	imagesapi.UnimplementedImagesServer
	items   []*imagesapi.Image
	deleted []string
	fail    string
}

func (s *pruneImageService) List(context.Context, *imagesapi.ListImagesRequest) (*imagesapi.ListImagesResponse, error) {
	return &imagesapi.ListImagesResponse{Images: s.items}, nil
}

func (s *pruneImageService) Delete(_ context.Context, req *imagesapi.DeleteImageRequest) (*emptypb.Empty, error) {
	if !req.Sync || req.Target == nil || req.Target.Digest == "" {
		return nil, status.Error(codes.InvalidArgument, "expected synchronous, target-guarded deletion")
	}
	if req.Name == s.fail {
		return nil, status.Error(codes.Internal, "injected deletion failure")
	}
	s.deleted = append(s.deleted, req.Name)
	return &emptypb.Empty{}, nil
}

// TestPruneImages exercises the real client and container inspection, including
// a foreign container and a partial delete failure.
func TestPruneImages(t *testing.T) {
	directory := t.TempDir()
	socket := filepath.Join(directory, "containerd.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	image := func(name, content string, managed bool) *imagesapi.Image {
		labels := map[string]string{}
		if managed {
			labels[imageOwnerLabel] = "true"
		}
		return &imagesapi.Image{Name: name, Labels: labels, Target: &typesapi.Descriptor{Digest: digest.FromString(content).String()}}
	}
	service := &pruneImageService{items: []*imagesapi.Image{
		image("referenced", "used", false), image("alias", "used", true),
		image("unused-a", "a", true), image("unused-b", "b", true),
		image("foreign", "foreign", false),
	}}
	containers := &containerService{items: map[string]*containersapi.Container{
		"foreign-container": {ID: "foreign-container", Image: "referenced"},
	}}
	server := grpc.NewServer()
	imagesapi.RegisterImagesServer(server, service)
	containersapi.RegisterContainersServer(server, containers)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	engine, err := New(Config{Socket: socket, StateDirectory: directory, LogDirectory: directory})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	service.fail = "unused-b"
	result, err := engine.PruneImages(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unused-b") || !strings.Contains(err.Error(), "unused-a") ||
		!reflect.DeepEqual(result.Deleted, []string{"unused-a"}) || !reflect.DeepEqual(service.deleted, result.Deleted) {
		t.Fatalf("partial result=%+v deleted=%v error=%v", result, service.deleted, err)
	}
	service.deleted = nil
	service.fail = ""
	containers.items["foreign-container"].Image = "missing"
	if _, err := engine.PruneImages(context.Background()); err == nil || len(service.deleted) != 0 {
		t.Fatalf("unresolved image: deletes=%v error=%v", service.deleted, err)
	}
	containers.items["foreign-container"].Image = "referenced"
	result, err = engine.PruneImages(context.Background())
	if err != nil || !reflect.DeepEqual(result.Deleted, []string{"unused-a", "unused-b"}) {
		t.Fatalf("prune result=%+v error=%v", result, err)
	}
}
