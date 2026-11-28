// This file applies and removes App services through authenticated HTTP requests.
package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/pktyagi1/veloos/internal/runtime"
)

type appApplyResult struct {
	App      string             `json:"app"`
	Services []appServiceResult `json:"services"`
}

type appServiceResult struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Action string `json:"action"`
	Status string `json:"status"`
}

func (c *command) apply(ctx context.Context, args []string) error {
	fs := c.flags("apply", "apply -f FILE [--replace]")
	file := fs.String("f", "", "VeloOS App YAML file, or - for stdin")
	replace := fs.Bool("replace", false, "recreate existing services (including mutable image tags)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("apply takes no positional arguments")
	}
	if *file == "" {
		return errors.New("apply requires -f FILE; use - for standard input")
	}
	manifest, err := c.readAppManifest(*file)
	if err != nil {
		return err
	}
	if err := validateAppManifest(manifest); err != nil {
		return fmt.Errorf("invalid app manifest: %w", err)
	}

	result := appApplyResult{App: manifest.Metadata.Name, Services: make([]appServiceResult, 0, len(manifest.Spec.Services))}
	for _, service := range manifest.Spec.Services {
		entry, err := c.applyService(ctx, manifest.Metadata.Name, service, *replace)
		if err != nil {
			if len(result.Services) > 0 {
				completed := make([]string, len(result.Services))
				for index, item := range result.Services {
					completed[index] = item.ID
				}
				return fmt.Errorf("apply app %q failed at service %q (%s); already applied: %s: %w",
					manifest.Metadata.Name, service.Name, manifest.Metadata.Name+"-"+service.Name,
					strings.Join(completed, ", "), err)
			}
			return fmt.Errorf("apply app %q at service %q (%s): %w", manifest.Metadata.Name, service.Name,
				manifest.Metadata.Name+"-"+service.Name, err)
		}
		result.Services = append(result.Services, entry)
	}
	return c.writeAppResults(result)
}

func (c *command) down(ctx context.Context, args []string) error {
	fs := c.flags("down", "down -f FILE")
	file := fs.String("f", "", "VeloOS App YAML file, or - for stdin")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("down takes no positional arguments")
	}
	if *file == "" {
		return errors.New("down requires -f FILE; use - for standard input")
	}
	manifest, err := c.readAppManifest(*file)
	if err != nil {
		return err
	}
	result := appApplyResult{App: manifest.Metadata.Name, Services: make([]appServiceResult, 0, len(manifest.Spec.Services))}
	for index := len(manifest.Spec.Services) - 1; index >= 0; index-- {
		service := manifest.Spec.Services[index]
		entry, err := c.downService(ctx, manifest.Metadata.Name, service)
		if err != nil {
			if len(result.Services) > 0 {
				completed := make([]string, len(result.Services))
				for index, item := range result.Services {
					completed[index] = item.ID
				}
				return fmt.Errorf("bring down app %q failed at service %q (%s); already removed: %s: %w",
					manifest.Metadata.Name, service.Name, manifest.Metadata.Name+"-"+service.Name,
					strings.Join(completed, ", "), err)
			}
			return fmt.Errorf("bring down app %q at service %q (%s): %w", manifest.Metadata.Name, service.Name,
				manifest.Metadata.Name+"-"+service.Name, err)
		}
		result.Services = append(result.Services, entry)
	}
	return c.writeAppResults(result)
}

func (c *command) writeAppResults(result appApplyResult) error {
	if c.output == "json" {
		return c.writeJSON(result)
	}
	for _, service := range result.Services {
		status := service.Status
		if status == "" {
			status = "-"
		}
		if _, err := fmt.Fprintf(c.out, "%s %s: %s\n", service.Action, service.ID, status); err != nil {
			return err
		}
	}
	return nil
}

func (c *command) downService(ctx context.Context, appName string, service appService) (appServiceResult, error) {
	result := appServiceResult{Name: service.Name, ID: appName + "-" + service.Name}
	path := "/api/v1/containers/" + url.PathEscape(result.ID)
	var existing runtime.ContainerDetails
	response, err := c.client.request(ctx, "GET", path, nil, &existing)
	if err != nil {
		if response != nil && response.StatusCode == http.StatusNotFound {
			result.Action, result.Status = "already absent", "absent"
			return result, nil
		}
		return result, err
	}
	if existing.App != appName {
		if existing.App == "" {
			return result, errors.New("container with this name is not owned by an App manifest; refusing to remove it")
		}
		return result, fmt.Errorf("container belongs to app %q, not %q", existing.App, appName)
	}
	if existing.Operation != "" {
		return result, fmt.Errorf("container has operation %q in progress", existing.Operation)
	}
	if existing.Status == "running" {
		if _, err := c.client.request(ctx, "POST", path+"/stop", nil, nil); err != nil {
			return result, fmt.Errorf("stop service: %w", err)
		}
	}
	if _, err := c.client.request(ctx, "DELETE", path, nil, nil); err != nil {
		return result, fmt.Errorf("delete service: %w", err)
	}
	result.Action, result.Status = "removed", "deleted"
	return result, nil
}

func (c *command) applyService(ctx context.Context, appName string, service appService, replace bool) (appServiceResult, error) {
	result := appServiceResult{Name: service.Name, ID: appName + "-" + service.Name}
	path := "/api/v1/containers/" + url.PathEscape(result.ID)
	var existing runtime.ContainerDetails
	response, err := c.client.request(ctx, "GET", path, nil, &existing)
	if err != nil {
		if response == nil || response.StatusCode != 404 {
			return result, err
		}
		request, err := service.createRequest(appName, result.ID)
		if err != nil {
			return result, err
		}
		if _, err := c.client.request(ctx, "POST", "/api/v1/containers", request, nil); err != nil {
			return result, fmt.Errorf("create container: %w", err)
		}
		if _, err := c.client.request(ctx, "POST", path+"/start", nil, nil); err != nil {
			return result, fmt.Errorf("container was created but could not be started: %w", err)
		}
		result.Action, result.Status = "created", "running"
		return result, nil
	}

	if existing.App != appName {
		if existing.App == "" {
			return result, errors.New("container with this name is not owned by an App manifest; refusing to adopt it")
		}
		return result, fmt.Errorf("container belongs to app %q, not %q", existing.App, appName)
	}
	if existing.Operation != "" {
		return result, fmt.Errorf("container has operation %q in progress", existing.Operation)
	}
	if replace {
		var pulled runtime.ImageInfo
		if _, err := c.client.request(ctx, "POST", "/api/v1/images/pull",
			runtime.ImageRequest{Reference: service.Image}, &pulled); err != nil {
			return result, fmt.Errorf("pull replacement image: %w", err)
		}
		if existing.Status == "running" {
			if _, err := c.client.request(ctx, "POST", path+"/stop", nil, nil); err != nil {
				return result, fmt.Errorf("stop existing container before replacement: %w", err)
			}
		}
		if _, err := c.client.request(ctx, "DELETE", path, nil, nil); err != nil {
			return result, fmt.Errorf("delete existing container before replacement: %w", err)
		}
		request, err := service.createRequest(appName, result.ID)
		if err != nil {
			return result, err
		}
		if _, err := c.client.request(ctx, "POST", "/api/v1/containers", request, nil); err != nil {
			return result, fmt.Errorf("old container was deleted but replacement creation failed: %w", err)
		}
		if _, err := c.client.request(ctx, "POST", path+"/start", nil, nil); err != nil {
			return result, fmt.Errorf("replacement was created but could not be started: %w", err)
		}
		result.Action, result.Status = "replaced", "running"
		return result, nil
	}
	imageReference := existing.ImageReference
	if imageReference == "" {
		imageReference = existing.Image
	}
	if imageReference != service.Image {
		return result, fmt.Errorf("image reference changed from %q to %q; rerun with --replace to recreate the container",
			imageReference, service.Image)
	}

	request, err := service.createRequest(appName, result.ID)
	if err != nil {
		return result, err
	}
	update := runtime.UpdateRequest{
		Args: request.Args, Env: request.Env, Settings: request.Settings, RestartIfNeeded: true,
	}
	var updated runtime.UpdateResult
	if _, err := c.client.request(ctx, "PUT", path, update, &updated); err != nil {
		return result, fmt.Errorf("update container: %w", err)
	}
	action := "unchanged"
	if len(updated.Changed) > 0 {
		action = "updated"
	}
	if !updated.Restarted && existing.Status != "running" {
		if _, err := c.client.request(ctx, "POST", path+"/start", nil, nil); err != nil {
			return result, fmt.Errorf("container settings were applied but it could not be started: %w", err)
		}
	}
	result.Action, result.Status = action, "running"
	return result, nil
}
