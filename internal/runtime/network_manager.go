// This file lets the user create, edit and delete networks, like virtual
// switches. The definitions themselves (validation, defaults) are
// in networks.go; the host work (VLANs, bridges, firewall) is in network.go.
//
// Safety rules, so a change can never break a running container:
//   - A network can only be edited while none of its containers is running.
//     (A running container's address and routes come from the old settings.)
//   - A network can only be deleted when no container uses it at all.
//   - The default network can be edited but never deleted, and stays NAT.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/containerd/errdefs"
)

// NetworkManager lists the network operations the API may use. It is part of
// the Engine interface.
type NetworkManager interface {
	ListNetworks(context.Context) ([]NetworkInfo, error)
	CreateNetwork(context.Context, NetworkSpec) (NetworkSpec, error)
	UpdateNetwork(ctx context.Context, name string, spec NetworkSpec) (NetworkSpec, error)
	DeleteNetwork(ctx context.Context, name string) error
	HostInterfaces(context.Context) ([]HostInterface, error)
}

// NetworkInfo is a network plus who uses it, as shown in the console.
type NetworkInfo struct {
	NetworkSpec
	Containers []string `json:"containers"` // every container configured to use this network
	Connected  []string `json:"connected"`  // the containers attached right now (running)
}

// networkUser is one container that refers to a network.
type networkUser struct {
	id       string
	settings Settings
	attached bool   // currently holds an address on the network
	netns    string // pinned network namespace while attached ("" otherwise)
	ip       string // current address while attached ("" otherwise)
}

// initialNetworks loads networks.json, or, without a file (tests), keeps only
// the default network in memory.
func initialNetworks(file, defaultSubnet string) ([]NetworkSpec, error) {
	if file != "" {
		specs, err := loadNetworks(file, defaultSubnet)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(specs, func(spec NetworkSpec) bool { return spec.Name == DefaultNetwork }) {
			return nil, fmt.Errorf("%s does not define the %q network", file, DefaultNetwork)
		}
		return specs, nil
	}
	if defaultSubnet == "" {
		defaultSubnet = DefaultSubnet
	}
	spec, err := NetworkSpec{Name: DefaultNetwork, Driver: DriverNAT, Subnet: defaultSubnet}.normalize()
	if err != nil {
		return nil, fmt.Errorf("default network: %w", err)
	}
	spec.Bridge = defaultBridge
	return []NetworkSpec{spec}, nil
}

// lookupNetwork returns a copy of the named network.
func (c *Containerd) lookupNetwork(name string) (NetworkSpec, error) {
	c.netLock.RLock()
	defer c.netLock.RUnlock()
	for _, spec := range c.networks {
		if spec.Name == name {
			return spec, nil
		}
	}
	return NetworkSpec{}, fmt.Errorf("%w: network %q does not exist", errdefs.ErrNotFound, name)
}

// snapshotNetworks returns a copy of all network definitions.
func (c *Containerd) snapshotNetworks() []NetworkSpec {
	c.netLock.RLock()
	defer c.netLock.RUnlock()
	return slices.Clone(c.networks)
}

// checkSettingsFit reports why a container's settings do not fit spec, or nil.
func checkSettingsFit(spec NetworkSpec, settings Settings) error {
	if spec.LAN() && len(settings.Ports) > 0 {
		return fmt.Errorf("network %s is a LAN network: its containers have their own address on your network, so ports are not published; remove the published ports", spec.Name)
	}
	if settings.StaticIP != "" {
		return checkStaticIP(spec, settings.StaticIP)
	}
	return nil
}

// checkNetworkChoice validates a new container's network settings against
// the network definitions. Mistakes are the user's, so they are "invalid
// argument" errors (HTTP 400).
func (c *Containerd) checkNetworkChoice(settings Settings) error {
	if settings.Network == NetworkNone {
		return nil
	}
	spec, err := c.lookupNetwork(settings.Network)
	if err != nil {
		return fmt.Errorf("%w: network %q does not exist", errdefs.ErrInvalidArgument, settings.Network)
	}
	if err := checkSettingsFit(spec, settings); err != nil {
		return fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	// Fail now rather than at the first Start if networking cannot work.
	if err := c.network.Ready(spec.Driver); err != nil {
		return fmt.Errorf("%w: %v", errdefs.ErrFailedPrecondition, err)
	}
	return nil
}

// prepareAttach is the first step of starting a container on a network: it
// checks everything and prepares the host, then returns the attach configuration.
// Problems here mean "cannot start right now" (HTTP 409).
func (c *Containerd) prepareAttach(settings Settings) (NetworkSpec, []byte, error) {
	failed := func(err error) (NetworkSpec, []byte, error) {
		return NetworkSpec{}, nil, fmt.Errorf("%w: %v", errdefs.ErrFailedPrecondition, err)
	}
	spec, err := c.lookupNetwork(settings.Network)
	if err != nil {
		return failed(err)
	}
	if err := c.network.Ready(spec.Driver); err != nil {
		return failed(err)
	}
	if err := checkSettingsFit(spec, settings); err != nil {
		return failed(err)
	}
	if !spec.LAN() {
		if err := checkHostPortsFree(settings.Ports); err != nil {
			return failed(err)
		}
	}
	if err := c.network.PrepareHost(spec); err != nil {
		return failed(err)
	}
	config, err := c.network.Config(spec, settings.StaticIP)
	if err != nil {
		return failed(err)
	}
	if len(config) > maxLabelBytes {
		return failed(fmt.Errorf("network configuration for %s is too large", spec.Name))
	}
	return spec, config, nil
}

// natNetworks lists the NAT networks for the firewall, sorted by bridge.
func natNetworks(specs []NetworkSpec) []NATNetwork {
	var networks []NATNetwork
	for _, spec := range specs {
		if !spec.LAN() && spec.Bridge != "" {
			networks = append(networks, NATNetwork{Name: spec.Name, Bridge: spec.Bridge, Subnet: spec.Subnet})
		}
	}
	sort.Slice(networks, func(i, j int) bool { return networks[i].Bridge < networks[j].Bridge })
	return networks
}

// syncIsolation (re)installs the whole host firewall (NAT, published ports,
// isolation between networks) and the rules inside each attached LAN container (a network created
// after the container started must be blocked too). The caller holds
// c.mutation, so no container starts or stops meanwhile.
func (c *Containerd) syncIsolation(ctx context.Context) error {
	specs := c.snapshotNetworks()
	users, err := c.networkUsers(ctx)
	if err != nil {
		return err
	}
	if err := c.network.SyncIsolation(ctx, isolationPlan(specs, users)); err != nil {
		return err
	}
	if err := c.syncDNS(users); err != nil {
		return fmt.Errorf("synchronize container DNS: %w", err)
	}
	var problems []error
	for _, spec := range specs {
		if !spec.LAN() {
			continue
		}
		blocked := blockedSubnets(specs, spec.Name)
		for _, user := range users[spec.Name] {
			if user.netns == "" {
				continue
			}
			// After a reboot the pinned file is gone; the supervisor then
			// releases the stale address, and the next start isolates again.
			if _, err := os.Stat(user.netns); err != nil {
				continue
			}
			if err := c.network.IsolateContainer(ctx, user.netns, blocked); err != nil {
				problems = append(problems, fmt.Errorf("container %s: %w", user.id, err))
			}
		}
	}
	return errors.Join(problems...)
}

// isolationPlan lists what the host firewall must contain: the NAT networks,
// every address that belongs to a LAN network (its pool and the static IPs of
// its containers), which NAT containers may not reach, and the addresses and
// published ports of the attached containers.
func isolationPlan(specs []NetworkSpec, users map[string][]networkUser) IsolationPlan {
	plan := IsolationPlan{NATNetworks: natNetworks(specs)}
	for _, spec := range specs {
		for _, user := range users[spec.Name] {
			if !user.attached || net.ParseIP(user.ip) == nil {
				continue
			}
			plan.Addresses = append(plan.Addresses, ContainerAddress{Network: spec.Name, Container: user.id, IP: user.ip})
			if spec.LAN() {
				continue // LAN containers do not publish ports
			}
			for _, port := range user.settings.Ports {
				plan.Published = append(plan.Published, PublishedPort{Container: user.id, IP: user.ip, PortMapping: port})
			}
		}
		if !spec.LAN() {
			continue
		}
		plan.LANAddresses = append(plan.LANAddresses, spec.RangeStart+"-"+spec.RangeEnd)
		for _, user := range users[spec.Name] {
			if ip := net.ParseIP(user.settings.StaticIP); ip != nil {
				plan.LANAddresses = append(plan.LANAddresses, ip.String())
			}
		}
	}
	// The same address may be listed twice (a pool and a static IP).
	sort.Strings(plan.LANAddresses)
	plan.LANAddresses = slices.Compact(plan.LANAddresses)
	return plan
}

// blockedSubnets lists the subnets a container on network name must not talk
// to: the subnets of every other network, NAT and LAN alike.
func blockedSubnets(specs []NetworkSpec, name string) []string {
	var blocked []string
	for _, spec := range specs {
		if spec.Name != name {
			blocked = append(blocked, spec.Subnet)
		}
	}
	sort.Strings(blocked)
	return blocked
}

// sameIP compares two IPv4 addresses written as text ("" never matches).
func sameIP(a, b string) bool {
	first, second := net.ParseIP(a), net.ParseIP(b)
	return first != nil && second != nil && first.Equal(second)
}

// networkUsers groups the managed containers by the network they use.
func (c *Containerd) networkUsers(ctx context.Context) (map[string][]networkUser, error) {
	containers, err := c.client.Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	users := map[string][]networkUser{}
	for _, container := range containers {
		labels, err := container.Labels(ctx)
		if err != nil {
			return nil, fmt.Errorf("read container %s: %w", container.ID(), err)
		}
		if labels[ownerLabel] != "true" {
			continue
		}
		settings, err := decodeSettings(labels)
		if err != nil {
			return nil, fmt.Errorf("container %s: %w", container.ID(), err)
		}
		if settings.Network == NetworkNone {
			continue
		}
		users[settings.Network] = append(users[settings.Network], networkUser{
			id: container.ID(), settings: settings, attached: labels[netnsLabel] != "" || labels[ipLabel] != "", netns: labels[netnsLabel], ip: labels[ipLabel],
		})
	}
	return users, nil
}

// ListNetworks returns every network with the containers that use it.
func (c *Containerd) ListNetworks(ctx context.Context) ([]NetworkInfo, error) {
	users, err := c.networkUsers(ctx)
	if err != nil {
		return nil, err
	}
	specs := c.snapshotNetworks()
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	result := make([]NetworkInfo, 0, len(specs))
	for _, spec := range specs {
		info := NetworkInfo{NetworkSpec: spec, Containers: []string{}, Connected: []string{}}
		for _, user := range users[spec.Name] {
			info.Containers = append(info.Containers, user.id)
			if user.attached {
				info.Connected = append(info.Connected, user.id)
			}
		}
		sort.Strings(info.Containers)
		sort.Strings(info.Connected)
		result = append(result, info)
	}
	return result, nil
}

// HostInterfaces lists the host NICs that can be the parent of a LAN network.
func (c *Containerd) HostInterfaces(context.Context) ([]HostInterface, error) {
	return listHostInterfaces()
}

// checkAgainstOthers checks that spec does not clash with the other networks
// or (for NAT networks) with the host's own subnets.
func checkAgainstOthers(spec NetworkSpec, others []NetworkSpec, hostNetworks []string) error {
	for _, other := range others {
		if subnetsOverlap(spec.Subnet, other.Subnet) {
			return fmt.Errorf("subnet %s overlaps network %s (%s)", spec.Subnet, other.Name, other.Subnet)
		}
		// The kernel does not allow macvlan and ipvlan on the same parent.
		if spec.LAN() && other.LAN() && spec.Master() == other.Master() && spec.Driver != other.Driver {
			return fmt.Errorf("interface %s is already used by %s network %s; macvlan and ipvlan cannot share an interface", spec.Master(), other.Driver, other.Name)
		}
	}
	if !spec.LAN() {
		for _, subnet := range hostNetworks {
			if subnetsOverlap(spec.Subnet, subnet) {
				return fmt.Errorf("subnet %s overlaps the host's own network %s; choose a private range that is not in use, e.g. 10.88.0.0/24", spec.Subnet, subnet)
			}
		}
	}
	return nil
}

// masterInUse reports whether another network uses the same LAN interface.
func masterInUse(spec NetworkSpec, others []NetworkSpec) bool {
	return slices.ContainsFunc(others, func(other NetworkSpec) bool { return other.LAN() && other.Master() == spec.Master() })
}

// without returns the specs except the one called name.
func without(specs []NetworkSpec, name string) []NetworkSpec {
	return slices.DeleteFunc(slices.Clone(specs), func(spec NetworkSpec) bool { return spec.Name == name })
}

// validateChange normalizes spec and checks it against the other networks and
// the host. It is shared by CreateNetwork and UpdateNetwork.
func (c *Containerd) validateChange(spec NetworkSpec, others []NetworkSpec) (NetworkSpec, error) {
	spec, err := spec.normalize()
	if err != nil {
		return spec, fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	var hostNetworks []string
	if !spec.LAN() {
		if hostNetworks, err = hostSubnets(); err != nil {
			return spec, err
		}
	}
	if err := checkAgainstOthers(spec, others, hostNetworks); err != nil {
		return spec, fmt.Errorf("%w: %v", errdefs.ErrInvalidArgument, err)
	}
	if err := c.network.Ready(spec.Driver); err != nil {
		return spec, fmt.Errorf("%w: %v", errdefs.ErrFailedPrecondition, err)
	}
	return spec, nil
}

// commitNetworks saves the new list to disk (if configured), then makes it
// current. The caller holds c.mutation and c.netLock for writing.
func (c *Containerd) commitNetworks(specs []NetworkSpec) error {
	if c.networkFile != "" {
		if err := saveNetworks(c.networkFile, specs); err != nil {
			return err
		}
	}
	c.networks = specs
	return nil
}

// CreateNetwork adds a network. LAN networks are checked against the host
// right away (parent NIC present, VLAN interface created).
func (c *Containerd) CreateNetwork(ctx context.Context, spec NetworkSpec) (NetworkSpec, error) {
	c.mutation.Lock()
	defer c.mutation.Unlock()
	current := c.snapshotNetworks()

	if slices.ContainsFunc(current, func(other NetworkSpec) bool { return other.Name == spec.Name }) {
		return spec, fmt.Errorf("%w: network %q already exists", errdefs.ErrAlreadyExists, spec.Name)
	}
	if len(current) >= maxNetworks {
		return spec, fmt.Errorf("%w: at most %d networks are supported", errdefs.ErrFailedPrecondition, maxNetworks)
	}
	spec, err := c.validateChange(spec, current)
	if err != nil {
		return spec, err
	}
	if !spec.LAN() {
		spec.Bridge = nextBridge(current)
	}
	if err := c.network.PrepareHost(spec); err != nil {
		return spec, fmt.Errorf("%w: %v", errdefs.ErrFailedPrecondition, err)
	}
	if err := c.setNetworks(append(current, spec)); err != nil {
		return spec, err
	}
	return spec, c.syncIsolation(ctx)
}

// setNetworks commits a new list under the write lock.
func (c *Containerd) setNetworks(specs []NetworkSpec) error {
	c.netLock.Lock()
	defer c.netLock.Unlock()
	return c.commitNetworks(specs)
}

// UpdateNetwork changes a network while none of its containers is running.
func (c *Containerd) UpdateNetwork(ctx context.Context, name string, spec NetworkSpec) (NetworkSpec, error) {
	if spec.Name == "" {
		spec.Name = name
	}
	if spec.Name != name {
		return spec, fmt.Errorf("%w: a network cannot be renamed; create a new one instead", errdefs.ErrInvalidArgument)
	}
	c.mutation.Lock()
	defer c.mutation.Unlock()

	current := c.snapshotNetworks()
	index := slices.IndexFunc(current, func(other NetworkSpec) bool { return other.Name == name })
	if index < 0 {
		return spec, fmt.Errorf("%w: network %q does not exist", errdefs.ErrNotFound, name)
	}
	old := current[index]
	if name == DefaultNetwork && spec.Driver != DriverNAT {
		return spec, fmt.Errorf("%w: the default network must stay a NAT network", errdefs.ErrInvalidArgument)
	}
	others := without(current, name)
	spec, err := c.validateChange(spec, others)
	if err != nil {
		return spec, err
	}

	// Containers that use the network must be stopped, and their saved
	// settings (static IP, ports) must still fit the new definition.
	users, err := c.networkUsers(ctx)
	if err != nil {
		return spec, err
	}
	var running []string
	for _, user := range users[name] {
		if user.attached {
			running = append(running, user.id)
			continue
		}
		if err := checkSettingsFit(spec, user.settings); err != nil {
			return spec, fmt.Errorf("%w: container %s: %v", errdefs.ErrFailedPrecondition, user.id, err)
		}
	}
	if len(running) > 0 {
		return spec, fmt.Errorf("%w: stop the containers using network %s first: %s", errdefs.ErrFailedPrecondition, name, strings.Join(running, ", "))
	}

	// Keep the bridge name of a NAT network, so the isolation rules and the
	// interface list stay familiar.
	if !spec.LAN() {
		spec.Bridge = old.Bridge
		if old.LAN() || spec.Bridge == "" {
			spec.Bridge = nextBridge(others)
		}
	}
	if err := c.network.PrepareHost(spec); err != nil {
		return spec, fmt.Errorf("%w: %v", errdefs.ErrFailedPrecondition, err)
	}
	// Remove the old host setup: the bridge still carries the old gateway
	// address, and an unused VLAN interface should not linger.
	removeVLAN := old.Master() != spec.Master() && !masterInUse(old, others)
	if err := c.network.RemoveHost(old, removeVLAN); err != nil {
		return spec, err
	}
	next := slices.Clone(current)
	next[index] = spec
	if err := c.setNetworks(next); err != nil {
		return spec, err
	}
	return spec, c.syncIsolation(ctx)
}

// DeleteNetwork removes a network that no container uses.
func (c *Containerd) DeleteNetwork(ctx context.Context, name string) error {
	if name == DefaultNetwork {
		return fmt.Errorf("%w: the default network cannot be deleted", errdefs.ErrFailedPrecondition)
	}
	c.mutation.Lock()
	defer c.mutation.Unlock()

	current := c.snapshotNetworks()
	index := slices.IndexFunc(current, func(other NetworkSpec) bool { return other.Name == name })
	if index < 0 {
		return fmt.Errorf("%w: network %q does not exist", errdefs.ErrNotFound, name)
	}
	users, err := c.networkUsers(ctx)
	if err != nil {
		return err
	}
	if len(users[name]) > 0 {
		ids := make([]string, 0, len(users[name]))
		for _, user := range users[name] {
			ids = append(ids, user.id)
		}
		sort.Strings(ids)
		return fmt.Errorf("%w: network %s is used by: %s; delete those containers or move them first", errdefs.ErrFailedPrecondition, name, strings.Join(ids, ", "))
	}
	spec := current[index]
	others := without(current, name)
	if err := c.network.RemoveHost(spec, !masterInUse(spec, others)); err != nil {
		return err
	}
	if err := c.setNetworks(others); err != nil {
		return err
	}
	return c.syncIsolation(ctx)
}
