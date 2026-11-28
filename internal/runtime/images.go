package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/errdefs"
)

const imageOwnerLabel = ownerLabel

type ImageInfo struct {
	Name      string    `json:"name"`
	Digest    string    `json:"digest"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
	Managed   bool      `json:"managed"`
}

type ImageRequest struct {
	Reference string `json:"reference"`
}

// ImagePruneResult lists removed image records, not reclaimed disk bytes:
// image layers can be shared or still protected by containerd leases.
type ImagePruneResult struct {
	Deleted []string `json:"deleted"`
}

type ImageManager interface {
	ListImages(context.Context) ([]ImageInfo, error)
	PullImage(context.Context, string) (ImageInfo, error)
	RemoveImage(context.Context, string) error
	PruneImages(context.Context) (ImagePruneResult, error)
}

func ValidateImageReference(reference string) error {
	if reference == "" || len(reference) > maxImageBytes || strings.TrimSpace(reference) != reference {
		return fmt.Errorf("%w: image reference must be 1-%d bytes without surrounding whitespace", errdefs.ErrInvalidArgument, maxImageBytes)
	}
	for _, char := range reference {
		if unicode.IsControl(char) || unicode.IsSpace(char) {
			return fmt.Errorf("%w: image reference contains whitespace or control characters", errdefs.ErrInvalidArgument)
		}
	}
	return nil
}

func (c *Containerd) pullImage(ctx context.Context, reference string, unpack bool) (client.Image, error) {
	if err := ValidateImageReference(reference); err != nil {
		return nil, err
	}
	options := []client.RemoteOpt{client.WithPullLabels(map[string]string{imageOwnerLabel: "true"})}
	if unpack {
		options = append(options, client.WithPullUnpack)
	}
	image, err := c.client.Pull(ctx, reference, options...)
	if err != nil {
		return nil, fmt.Errorf("pull image %q: %w", reference, err)
	}
	metadata := image.Metadata()
	labels := make(map[string]string, len(metadata.Labels)+1)
	for key, value := range metadata.Labels {
		labels[key] = value
	}
	labels[imageOwnerLabel] = "true"
	metadata.Labels = labels
	updated, err := c.client.ImageService().Update(ctx, metadata, "labels")
	if err != nil {
		return nil, fmt.Errorf("mark image %q as VeloOS-managed: %w", reference, err)
	}
	image, err = c.client.GetImage(ctx, updated.Name)
	if err != nil {
		return nil, fmt.Errorf("reload managed image %q: %w", updated.Name, err)
	}
	return image, nil
}

func imageInfo(ctx context.Context, image client.Image) (ImageInfo, error) {
	size, err := image.Size(ctx)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("read image %q size: %w", image.Name(), err)
	}
	return ImageInfo{
		Name: image.Name(), Digest: image.Target().Digest.String(), SizeBytes: size,
		CreatedAt: image.Metadata().CreatedAt, Managed: image.Labels()[imageOwnerLabel] == "true",
	}, nil
}

func (c *Containerd) ListImages(ctx context.Context) ([]ImageInfo, error) {
	images, err := c.client.ListImages(ctx)
	if err != nil {
		return nil, fmt.Errorf("list images: %w", err)
	}
	result := make([]ImageInfo, 0, len(images))
	for _, image := range images {
		info, err := imageInfo(ctx, image)
		if err != nil {
			return nil, err
		}
		result = append(result, info)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

func (c *Containerd) PullImage(ctx context.Context, reference string) (ImageInfo, error) {
	if err := ValidateImageReference(reference); err != nil {
		return ImageInfo{}, err
	}
	c.mutation.Lock()
	defer c.mutation.Unlock()
	image, err := c.pullImage(ctx, reference, true)
	if err != nil {
		return ImageInfo{}, err
	}
	return imageInfo(ctx, image)
}

// pruneCandidates protects both the exact image reference and all aliases of
// an image used by any container, including containers not owned by VeloOS.
// Callers must resolve every non-empty container image before invoking it.
func pruneCandidates(all []images.Image, references []string) ([]images.Image, error) {
	byName := make(map[string]images.Image, len(all))
	for _, image := range all {
		byName[image.Name] = image
	}
	protectedNames := make(map[string]bool)
	protectedDigests := make(map[string]bool)
	for _, reference := range references {
		if reference == "" {
			continue
		}
		image, exists := byName[reference]
		if !exists {
			return nil, fmt.Errorf("cannot safely prune: container image %q is missing from image inventory", reference)
		}
		if image.Target.Digest == "" {
			return nil, fmt.Errorf("cannot safely prune: container image %q has no target digest", reference)
		}
		protectedNames[reference] = true
		protectedDigests[image.Target.Digest.String()] = true
	}
	candidates := make([]images.Image, 0)
	for _, image := range all {
		if image.Labels[imageOwnerLabel] != "true" || protectedNames[image.Name] || protectedDigests[image.Target.Digest.String()] {
			continue
		}
		if image.Target.Digest == "" {
			return nil, fmt.Errorf("cannot safely prune: managed image %q has no target digest", image.Name)
		}
		candidates = append(candidates, image)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	return candidates, nil
}

// PruneImages removes only managed images unused by every container in the
// namespace. VeloOS mutations are serialized through the complete operation.
func (c *Containerd) PruneImages(ctx context.Context) (ImagePruneResult, error) {
	c.mutation.Lock()
	defer c.mutation.Unlock()
	result := ImagePruneResult{Deleted: []string{}}
	all, err := c.client.ImageService().List(ctx)
	if err != nil {
		return result, fmt.Errorf("list images before prune: %w", err)
	}
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return result, fmt.Errorf("list containers before image prune: %w", err)
	}
	references := make([]string, 0, len(containers))
	for _, container := range containers {
		info, err := container.Info(ctx)
		if err != nil {
			return result, fmt.Errorf("inspect container %q before image prune: %w", container.ID(), err)
		}
		references = append(references, info.Image)
	}
	candidates, err := pruneCandidates(all, references)
	if err != nil {
		return result, err
	}
	for _, image := range candidates {
		if err := c.client.ImageService().Delete(ctx, image.Name, images.SynchronousDelete(), images.DeleteTarget(&image.Target)); err != nil {
			return result, fmt.Errorf("image prune stopped at %q; already removed %v: %w", image.Name, result.Deleted, err)
		}
		result.Deleted = append(result.Deleted, image.Name)
	}
	return result, nil
}

func (c *Containerd) RemoveImage(ctx context.Context, reference string) error {
	if err := ValidateImageReference(reference); err != nil {
		return err
	}
	c.mutation.Lock()
	defer c.mutation.Unlock()

	image, err := c.client.GetImage(ctx, reference)
	if err != nil {
		return fmt.Errorf("find image %q: %w", reference, err)
	}
	if image.Labels()[imageOwnerLabel] != "true" {
		return fmt.Errorf("%w: image %q is not managed by VeloOS", errdefs.ErrPermissionDenied, reference)
	}
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return fmt.Errorf("check image users: %w", err)
	}
	for _, container := range containers {
		info, err := container.Info(ctx)
		if err != nil {
			return fmt.Errorf("inspect container %q before image removal: %w", container.ID(), err)
		}
		if info.Image == reference {
			return fmt.Errorf("%w: image %q is referenced by container %q", errdefs.ErrFailedPrecondition, reference, container.ID())
		}
		if info.Image == "" {
			continue
		}
		referencedImage, err := c.client.GetImage(ctx, info.Image)
		if err != nil {
			if errdefs.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("inspect image used by container %q: %w", container.ID(), err)
		}
		if referencedImage.Target().Digest == image.Target().Digest {
			return fmt.Errorf("%w: image %q shares content with image used by container %q", errdefs.ErrFailedPrecondition, reference, container.ID())
		}
	}
	if err := c.client.ImageService().Delete(ctx, reference, images.SynchronousDelete()); err != nil {
		return fmt.Errorf("remove image %q: %w", reference, err)
	}
	return nil
}
