// This file parses and validates App manifests and converts service settings.
package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/pktyagi1/veloos/internal/runtime"
	"gopkg.in/yaml.v3"
)

const maxAppServices = 64

type appManifest struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Services []appService `yaml:"services"`
	} `yaml:"spec"`
}

type appService struct {
	Name      string            `yaml:"name"`
	Image     string            `yaml:"image"`
	Command   []string          `yaml:"command"`
	Env       map[string]string `yaml:"env"`
	Network   string            `yaml:"network"`
	StaticIP  string            `yaml:"static_ip"`
	Ports     []string          `yaml:"ports"`
	Mounts    []appMount        `yaml:"mounts"`
	Restart   string            `yaml:"restart"`
	MemoryMiB int               `yaml:"memory_mib"`
	CPUs      float64           `yaml:"cpus"`
	PidsLimit int               `yaml:"pids_limit"`
}

type appMount struct {
	Type     string `yaml:"type"`
	Source   string `yaml:"source"`
	Target   string `yaml:"target"`
	ReadOnly *bool  `yaml:"read_only"`
	SELinux  string `yaml:"selinux"`
}

func parseAppManifest(data []byte) (appManifest, error) {
	var manifest appManifest
	if len(data) > 32*1024 {
		return manifest, errors.New("app manifest exceeds 32 KiB")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&manifest); err != nil {
		return manifest, fmt.Errorf("invalid app manifest: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return manifest, errors.New("app manifest must contain exactly one YAML document")
		}
		return manifest, fmt.Errorf("invalid trailing YAML: %w", err)
	}
	if manifest.APIVersion != "veloos.io/v1" {
		return manifest, fmt.Errorf("apiVersion must be %q", "veloos.io/v1")
	}
	if manifest.Kind != "App" {
		return manifest, errors.New("kind must be App")
	}
	if manifest.Metadata.Name == "" {
		return manifest, errors.New("metadata.name is required")
	}
	if len(manifest.Spec.Services) == 0 || len(manifest.Spec.Services) > maxAppServices {
		return manifest, fmt.Errorf("spec.services must contain between 1 and %d services", maxAppServices)
	}
	seen := make(map[string]struct{}, len(manifest.Spec.Services))
	for index, service := range manifest.Spec.Services {
		if service.Name == "" {
			return manifest, fmt.Errorf("spec.services[%d].name is required", index)
		}
		if _, exists := seen[service.Name]; exists {
			return manifest, fmt.Errorf("duplicate service name %q", service.Name)
		}
		seen[service.Name] = struct{}{}
		id := manifest.Metadata.Name + "-" + service.Name
		if err := runtime.ValidateCreate(runtime.CreateRequest{ID: id, App: manifest.Metadata.Name, Image: "busybox"}); err != nil {
			return manifest, fmt.Errorf("service %q: %w", service.Name, err)
		}
	}
	return manifest, nil
}

func validateAppManifest(manifest appManifest) error {
	for _, service := range manifest.Spec.Services {
		request, err := service.createRequest(manifest.Metadata.Name, manifest.Metadata.Name+"-"+service.Name)
		if err != nil {
			return fmt.Errorf("service %q: %w", service.Name, err)
		}
		if err := runtime.ValidateCreate(request); err != nil {
			return fmt.Errorf("service %q: %w", service.Name, err)
		}
	}
	return nil
}

func (service appService) createRequest(appName, id string) (runtime.CreateRequest, error) {
	request := runtime.CreateRequest{
		ID: id, App: appName, Image: service.Image, Args: append([]string(nil), service.Command...),
		Env: service.Env,
		Settings: runtime.Settings{
			Network: service.Network, StaticIP: service.StaticIP, Restart: service.Restart,
			MemoryMiB: service.MemoryMiB, CPUs: service.CPUs, PidsLimit: service.PidsLimit,
		},
	}
	for _, value := range service.Ports {
		port, err := parsePort(value)
		if err != nil {
			return request, err
		}
		request.Ports = append(request.Ports, port)
	}
	for _, mount := range service.Mounts {
		readOnly := mount.Type == "host_path"
		if mount.ReadOnly != nil {
			readOnly = *mount.ReadOnly
		}
		request.Mounts = append(request.Mounts, runtime.VolumeMount{
			Type: mount.Type, Source: mount.Source, Target: mount.Target, ReadOnly: readOnly, SELinux: mount.SELinux,
		})
	}
	return request, nil
}

func (c *command) readAppManifest(path string) (appManifest, error) {
	var reader io.Reader = c.in
	if path != "-" {
		input, err := os.Open(path)
		if err != nil {
			return appManifest{}, fmt.Errorf("open app manifest: %w", err)
		}
		defer input.Close()
		reader = input
	}
	data, err := io.ReadAll(io.LimitReader(reader, 32*1024+1))
	if err != nil {
		return appManifest{}, fmt.Errorf("read app manifest: %w", err)
	}
	return parseAppManifest(data)
}
