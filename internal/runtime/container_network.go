// This file checks container network claims and releases network attachments.
package runtime

import (
	"context"
	"fmt"
	"os"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/netns"
	"github.com/containerd/errdefs"
)

// checkClaims makes sure no other VeloOS container already publishes one of
// these host ports or uses the same static IP on the same network. Port
// forwarding rules do not open a socket on the host, and two containers with
// one address break each other, so these would otherwise fail silently.
func (c *Containerd) checkClaims(ctx context.Context, id string, wanted Settings) error {
	if len(wanted.Ports) == 0 && wanted.StaticIP == "" {
		return nil
	}
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, container := range containers {
		labels, err := container.Labels(ctx)
		if err != nil {
			return fmt.Errorf("read container %s: %w", container.ID(), err)
		}
		if labels[ownerLabel] != "true" || container.ID() == id {
			continue
		}
		settings, err := decodeSettings(labels)
		if err != nil {
			return fmt.Errorf("container %s: %w", container.ID(), err)
		}
		if wanted.StaticIP != "" && settings.Network == wanted.Network && sameIP(settings.StaticIP, wanted.StaticIP) {
			return fmt.Errorf("%w: static IP %s on network %s is already used by container %s", errdefs.ErrAlreadyExists, wanted.StaticIP, wanted.Network, container.ID())
		}
		for _, existing := range settings.Ports {
			for _, port := range wanted.Ports {
				if portsOverlap(existing, port) {
					return fmt.Errorf("%w: host port %d/%s is already published by container %s", errdefs.ErrAlreadyExists, port.HostPort, port.Protocol, container.ID())
				}
			}
		}
	}
	return nil
}

// attachedLabelsCleared are the label values that mean "not attached".
var attachedLabelsCleared = map[string]string{ipLabel: "", netnsLabel: "", networkConfigLabel: ""}

// releaseNetwork frees a container's IP address and published ports.
// It is safe to call when nothing is attached.
func (c *Containerd) releaseNetwork(ctx context.Context, container client.Container, settings Settings) error {
	if settings.Network == NetworkNone {
		return nil
	}
	labels, err := container.Labels(ctx)
	if err != nil {
		return fmt.Errorf("read container labels: %w", err)
	}
	if labels[netnsLabel] == "" && labels[ipLabel] == "" && labels[networkConfigLabel] == "" {
		return nil // nothing is attached
	}
	config := []byte(labels[networkConfigLabel])
	if len(config) == 0 {
		// Attached by a VeloOS version that did not store the configuration:
		// rebuild it from the current network definition.
		spec, err := c.lookupNetwork(settings.Network)
		if err != nil {
			return err
		}
		if config, err = c.network.Config(spec, settings.StaticIP); err != nil {
			return err
		}
	}
	if err := c.detachPinned(ctx, container.ID(), labels[netnsLabel], config, settings.Ports); err != nil {
		return err
	}
	return c.setLabels(ctx, container, attachedLabelsCleared)
}

// detachPinned disconnects a container from the network and then removes its
// pinned network namespace. Both steps are safe to repeat.
//
// Why pin at all? When a container crashes, its process (and /proc/<pid>/ns/net)
// is gone. The pinned copy keeps the namespace (and the container's end of
// its network interface) alive until Detach has cleaned up properly.
func (c *Containerd) detachPinned(ctx context.Context, id, netnsPath string, config []byte, ports []PortMapping) error {
	if c.dns != nil {
		if err := c.dns.remove(id); err != nil {
			return fmt.Errorf("stop container DNS: %w", err)
		}
	}
	if netnsPath != "" {
		if _, err := os.Stat(netnsPath); err != nil {
			netnsPath = "" // e.g. after a reboot; Detach then does best-effort cleanup
		}
	}
	if err := c.network.Detach(ctx, id, netnsPath, config, ports); err != nil {
		return err
	}
	if netnsPath == "" {
		return nil
	}
	if err := netns.LoadNetNS(netnsPath).Remove(); err != nil {
		return fmt.Errorf("remove network namespace: %w", err)
	}
	return nil
}
