// This file defines how the rest of the runtime talks to networking: the
// Network interface, the firewall plan, and small host helpers (listing host
// NICs, checking free ports, generating /etc/resolv.conf and /etc/hosts).
//
// The real implementation is VeloOS's own (netnative.go, ipam.go,
// firewall.go, netcompat.go). It talks to the Linux kernel directly through
// netlink and needs no CNI plugins and no nft/iptables programs.
//
// How a container gets its network (see startTask in container_tasks.go):
//
//	containerd creates the container's process in a brand-new, empty network
//	namespace but does not let it run yet. While it is paused we "pin" that
//	namespace to a file under /run/veloos/netns and call Attach with it, so
//	the network is ready before the app's first line of code runs. When the
//	container stops (or crashes) we call Detach with the same pinned file and
//	the same configuration, which gives the IP address and published ports back.
package runtime

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Network attaches containers to networks and prepares the host for them.
// It is an interface so tests can use a fake, and a future version can
// provide an overlay network.
type Network interface {
	// Ready returns nil if networks of this driver can be used, or an error
	// explaining why not.
	Ready(driver string) error
	// Config builds the configuration that connects one container to spec.
	// staticIP is "" for an automatic address from the pool. velod stores it,
	// so Detach later gets exactly what Attach got.
	Config(spec NetworkSpec, staticIP string) ([]byte, error)
	// Attach connects the network namespace at netnsPath using config and
	// returns the container's IPv4 address.
	Attach(ctx context.Context, id, netnsPath string, config []byte, ports []PortMapping) (string, error)
	// Detach releases everything Attach set up. It must get the same config.
	// netnsPath may be "" if the namespace no longer exists. It is safe to
	// call more than once.
	Detach(ctx context.Context, id, netnsPath string, config []byte, ports []PortMapping) error
	// PrepareHost makes sure the host side exists: the bridge of a NAT
	// network, or the parent NIC (and VLAN sub-interface) of a LAN network.
	PrepareHost(spec NetworkSpec) error
	// RemoveHost deletes what VeloOS created on the host for spec (its bridge
	// or VLAN interface, and its address records). removeVLAN is false while
	// another network still uses the same VLAN interface.
	RemoveHost(spec NetworkSpec, removeVLAN bool) error
	// SyncIsolation makes the host firewall match plan (see IsolationPlan).
	SyncIsolation(ctx context.Context, plan IsolationPlan) error
	// IsolateContainer replaces the firewall rules INSIDE one LAN container's
	// network namespace, so it can neither send to nor receive from the
	// blocked subnets (the subnets of all other VeloOS networks).
	IsolateContainer(ctx context.Context, netnsPath string, blocked []string) error
	// Repair re-installs the host firewall if another program removed or
	// changed it. repaired reports whether anything had to be fixed.
	Repair(ctx context.Context) (repaired bool, err error)
}

// IsolationPlan is everything the host firewall must contain. velod builds it
// from the network definitions and the attached containers.
type IsolationPlan struct {
	// NATNetworks get internet access (masquerade) and are kept apart from
	// each other.
	NATNetworks []NATNetwork
	// LANAddresses are the addresses that belong to LAN networks: each
	// automatic pool ("192.168.1.200-192.168.1.220") and each static IP of a
	// LAN container ("192.168.1.50"). NAT containers may not reach them
	// through the host.
	LANAddresses []string
	// Published are the published ports of all attached containers.
	Published []PublishedPort
	// Addresses are the addresses attached containers hold right now.
	Addresses []ContainerAddress
}

// NATNetwork is one NAT network as the firewall sees it.
type NATNetwork struct {
	Name   string
	Bridge string
	Subnet string
}

// PublishedPort is one published port of an attached container.
type PublishedPort struct {
	Container string
	IP        string // the container's address
	PortMapping
}

// ContainerAddress records that a container holds an address on a network.
type ContainerAddress struct {
	Network   string
	Container string
	IP        string
}

// NetworkConfig says where networking keeps its data.
type NetworkConfig struct {
	// StateDirectory holds the IP address records. It should be under /run,
	// which Linux empties on every boot: after a reboot no container holds an
	// address any more.
	StateDirectory string
}

// DefaultNetworkConfig returns the standard single-node settings.
func DefaultNetworkConfig() NetworkConfig {
	return NetworkConfig{StateDirectory: "/run/veloos/network"}
}

// vlanAlias marks VLAN interfaces that VeloOS created itself, so RemoveHost
// never deletes a VLAN interface the administrator set up by hand.
const vlanAlias = "veloos-managed"

// commandRunner runs a host program with optional standard input. Tests replace
// it with a fake that only records the commands.
type commandRunner func(ctx context.Context, stdin, name string, arguments ...string) ([]byte, error)

// runCommand is the real commandRunner.
func runCommand(ctx context.Context, stdin, name string, arguments ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, arguments...)
	command.Stdin = strings.NewReader(stdin)
	output, err := command.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", name, strings.Join(arguments, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

// ---- Host interfaces -------------------------------------------------------

// HostInterface describes one network interface of the host. The console
// shows these when the user picks a parent for a LAN network.
type HostInterface struct {
	Name      string   `json:"name"`
	MAC       string   `json:"mac,omitempty"`
	Addresses []string `json:"addresses"` // IPv4 addresses in CIDR form, e.g. 192.168.1.20/24
	Up        bool     `json:"up"`
	// Wireless interfaces usually reject macvlan (the access point only
	// accepts the laptop's own MAC address); ipvlan works there.
	Wireless bool `json:"wireless"`
}

// virtualInterfacePrefixes are interfaces created by container tools. They are
// never sensible LAN parents, so the list hides them.
var virtualInterfacePrefixes = []string{"veth", bridgePrefix, "cni", "docker", "br-", "virbr", "flannel", "cali", "tun", "tap"}

// listHostInterfaces returns the host's physical-looking interfaces.
func listHostInterfaces() ([]HostInterface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list host interfaces: %w", err)
	}
	result := []HostInterface{}
	for _, item := range interfaces {
		if item.Flags&net.FlagLoopback != 0 || hasAnyPrefix(item.Name, virtualInterfacePrefixes) {
			continue
		}
		entry := HostInterface{Name: item.Name, MAC: item.HardwareAddr.String(), Addresses: []string{}, Up: item.Flags&net.FlagUp != 0}
		if _, err := os.Stat(filepath.Join("/sys/class/net", item.Name, "wireless")); err == nil {
			entry.Wireless = true
		}
		addresses, err := item.Addrs()
		if err != nil {
			return nil, fmt.Errorf("read addresses of %s: %w", item.Name, err)
		}
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok && network.IP.To4() != nil {
				entry.Addresses = append(entry.Addresses, network.String())
			}
		}
		result = append(result, entry)
	}
	return result, nil
}

// hostSubnets returns the IPv4 subnets of the host's own interfaces, except
// VeloOS bridges. A NAT network must not overlap them, or the host could no
// longer reach that part of its real network.
func hostSubnets() ([]string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list host interfaces: %w", err)
	}
	var subnets []string
	for _, item := range interfaces {
		if item.Flags&net.FlagLoopback != 0 || strings.HasPrefix(item.Name, bridgePrefix) {
			continue
		}
		addresses, err := item.Addrs()
		if err != nil {
			continue // the interface may have just disappeared
		}
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok && network.IP.To4() != nil {
				subnets = append(subnets, (&net.IPNet{IP: network.IP.Mask(network.Mask), Mask: network.Mask}).String())
			}
		}
	}
	return subnets, nil
}

func hasAnyPrefix(text string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

// UnavailableNetwork is used when networking cannot be set up (for example
// velod does not run as root). velod still runs, isolated containers work, and
// containers on a network get a clear error message instead of a crash.
type UnavailableNetwork struct{ Reason error }

func (u UnavailableNetwork) Ready(string) error {
	return fmt.Errorf("container networking is unavailable: %w", u.Reason)
}

func (u UnavailableNetwork) Config(NetworkSpec, string) ([]byte, error) { return nil, u.Ready("") }

func (u UnavailableNetwork) Attach(context.Context, string, string, []byte, []PortMapping) (string, error) {
	return "", u.Ready("")
}

// Detach has nothing to release, because Attach never succeeded.
func (u UnavailableNetwork) Detach(context.Context, string, string, []byte, []PortMapping) error {
	return nil
}

func (u UnavailableNetwork) PrepareHost(NetworkSpec) error { return u.Ready("") }

func (u UnavailableNetwork) RemoveHost(NetworkSpec, bool) error { return nil }

func (u UnavailableNetwork) SyncIsolation(context.Context, IsolationPlan) error { return nil }

func (u UnavailableNetwork) IsolateContainer(context.Context, string, []string) error {
	return u.Ready("")
}

func (u UnavailableNetwork) Repair(context.Context) (bool, error) { return false, nil }

// checkHostPortsFree tries to open each published port on the host for a
// moment. If another program (or velod's own console) already uses the port,
// forwarding it to a container would silently break that program, so we refuse.
func checkHostPortsFree(ports []PortMapping) error {
	for _, port := range ports {
		address := net.JoinHostPort(port.HostIP, fmt.Sprint(port.HostPort))
		var err error
		if port.Protocol == "udp" {
			var connection net.PacketConn
			if connection, err = net.ListenPacket("udp4", address); err == nil {
				err = connection.Close()
			}
		} else {
			var listener net.Listener
			if listener, err = net.Listen("tcp4", address); err == nil {
				err = listener.Close()
			}
		}
		if err != nil {
			return fmt.Errorf("host port %d/%s is not available: %w", port.HostPort, port.Protocol, err)
		}
	}
	return nil
}

// ---- Generated /etc files ------------------------------------------------
//
// A container with its own network namespace cannot use the host's
// /etc/resolv.conf directly: on Ubuntu it points to 127.0.0.53, which is the
// HOST's loopback and unreachable from inside the container. So for every
// container we write small resolv.conf and hosts files and bind-mount them
// (read-only) over /etc/resolv.conf and /etc/hosts.

// hostResolvConfPaths are tried in order. The first is systemd-resolved's list
// of the real upstream DNS servers.
var hostResolvConfPaths = []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"}

// fallbackNameservers are used only if the host has no usable DNS server
// (the same fallback Docker uses).
var fallbackNameservers = []string{"8.8.8.8", "8.8.4.4"}

// containerResolvConf builds a resolv.conf for containers from the host's.
func containerResolvConf() string {
	for _, path := range hostResolvConfPaths {
		if data, err := os.ReadFile(path); err == nil {
			if content, ok := filterResolvConf(string(data)); ok {
				return content
			}
		}
	}
	var builder strings.Builder
	for _, server := range fallbackNameservers {
		builder.WriteString("nameserver " + server + "\n")
	}
	return builder.String()
}

// filterResolvConf keeps only lines that work inside a container: nameservers
// that are not loopback addresses, plus search and options lines.
// ok is false when no usable nameserver remains.
func filterResolvConf(content string) (result string, ok bool) {
	var builder strings.Builder
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "nameserver":
			if ip := net.ParseIP(fields[1]); ip != nil && !ip.IsLoopback() {
				builder.WriteString("nameserver " + fields[1] + "\n")
				ok = true
			}
		case "search", "options":
			builder.WriteString(strings.Join(fields, " ") + "\n")
		}
	}
	return builder.String(), ok
}

// containerHosts builds /etc/hosts so the container can resolve its own name.
// ip is empty for isolated containers; they use 127.0.1.1 like Debian does.
func containerHosts(hostname, ip string) string {
	if ip == "" {
		ip = "127.0.1.1"
	}
	return "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n" + ip + "\t" + hostname + "\n"
}
