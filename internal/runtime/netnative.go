// This file connects containers to networks using VeloOS's own code. It
// replaces the CNI plugin programs (bridge, macvlan, ipvlan, host-local,
// static, portmap, firewall, loopback): everything is done from Go by talking
// to the Linux kernel directly over netlink, the same interface the "ip" and
// "nft" tools use. Nothing outside velod is needed or run, except the small
// compatibility step for other firewalls (see netcompat.go).
//
// What happens when a container joins a network:
//
//	NAT network (a private virtual switch with internet access through the host)
//	  1. The bridge (velo0, velo1, ...) is created if needed and given the
//	     gateway address, e.g. 10.42.0.1/24.
//	  2. An IP address is reserved (ipam.go).
//	  3. A "veth pair" is created: a virtual cable with two ends. One end
//	     (veth<hash>) is plugged into the bridge; the other end is created
//	     directly inside the container's network namespace.
//	  4. Inside the container that end is renamed eth0, gets the address, and
//	     a default route via the gateway. "lo" (127.0.0.1) is switched on.
//	  5. The firewall table is rebuilt (firewall.go): internet access (NAT),
//	     published ports and isolation from other networks.
//
//	LAN network (containers get their own address on your real network)
//	  Same, but instead of a veth pair a macvlan or ipvlan interface is
//	  created on the host NIC (or its VLAN sub-interface) and moved into the
//	  container. Traffic then goes straight out of the NIC.
//
// Leaving a network undoes the same steps. Deleting a namespace's end of a
// veth pair also deletes the other end, so nothing is left on the bridge.
package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// containerInterface is the name of the network interface inside containers.
const containerInterface = "eth0"

// compatInterval is how often the other firewalls (Docker, ufw, firewalld)
// are checked again. Their tools are slower than netlink, so not every pass.
const compatInterval = time.Minute

// compatMinInterval is the shortest gap between checks that another program's
// firewall change triggers, so a program that keeps changing its chains cannot
// make velod run firewall-cmd or iptables on every supervisor pass.
const compatMinInterval = 10 * time.Second

// attachConfig is what Config returns and Detach receives. velod stores it in
// a container label, so a container is always detached with exactly the
// settings it was attached with, even if the network was edited since.
type attachConfig struct {
	Version  int         `json:"veloos_network"` // 1; tells it apart from old CNI configurations
	Network  NetworkSpec `json:"network"`
	StaticIP string      `json:"static_ip,omitempty"`
}

// nativeNetwork is the real Network.
type nativeNetwork struct {
	ipam   *ipAllocator
	compat *firewallCompat

	// mutex guards plan and lastCompat. The plan is the last complete
	// description of what the firewall must contain.
	mutex      sync.Mutex
	plan       *IsolationPlan
	lastCompat time.Time

	// foreignChange is set when another program changed its nftables tables
	// or chains since the last compatibility check.
	foreignChange atomic.Bool
}

// NewNetwork prepares VeloOS's own networking. It checks that the kernel's
// nftables can be used (this needs root) and removes the rules of older VeloOS
// versions. config.StateDirectory holds the IP address records.
func NewNetwork(config NetworkConfig) (Network, error) {
	if config.StateDirectory == "" {
		return nil, errors.New("network configuration needs a state directory")
	}
	conn, err := nftables.New()
	if err != nil {
		return nil, fmt.Errorf("open nftables: %w", err)
	}
	if _, err := conn.ListTables(); err != nil {
		return nil, fmt.Errorf("cannot use the kernel's nftables (velod must run as root on Linux 4.18 or newer with nf_tables): %w", err)
	}
	// Older VeloOS versions kept isolation rules in "inet veloos". Remove
	// them so two sets of rules never disagree.
	if err := deleteTable(conn, nftables.TableFamilyINet, firewallTable); err != nil {
		return nil, fmt.Errorf("remove old firewall table: %w", err)
	}
	ipam, err := newIPAllocator(filepath.Join(config.StateDirectory, "ipam.json"))
	if err != nil {
		return nil, err
	}
	network := &nativeNetwork{ipam: ipam, compat: newFirewallCompat()}
	// Without the watcher the periodic check still repairs everything, only
	// later, so a failure here is not fatal.
	_ = watchForeignFirewalls(func() { network.foreignChange.Store(true) })
	return network, nil
}

// Ready: native networking needs no extra programs, so every driver is ready.
func (n *nativeNetwork) Ready(string) error { return nil }

func (n *nativeNetwork) Config(spec NetworkSpec, staticIP string) ([]byte, error) {
	return json.Marshal(attachConfig{Version: 1, Network: spec, StaticIP: staticIP})
}

// parseAttachConfig reads a stored configuration. legacy is true for the CNI
// configurations written by older VeloOS versions; for those only the
// network name is known.
func parseAttachConfig(data []byte) (config attachConfig, legacy bool, err error) {
	if err := json.Unmarshal(data, &config); err != nil {
		return config, false, fmt.Errorf("read network configuration: %w", err)
	}
	if config.Version != 0 {
		return config, false, nil
	}
	// Old CNI format: {"name": "veloos" or "veloos-<network>", "plugins": [...]}.
	var old struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &old); err != nil || !strings.HasPrefix(old.Name, "veloos") {
		return config, false, errors.New("unknown network configuration format")
	}
	config.Network.Name = DefaultNetwork
	if name, ok := strings.CutPrefix(old.Name, "veloos-"); ok {
		config.Network.Name = name
	}
	return config, true, nil
}

// interfaceNames returns the host-side veth name and the temporary name of
// the container's end for container id. Interface names may be at most 15
// characters, and container names can be longer, so a short hash is used.
func interfaceNames(id string) (host, temporary string) {
	sum := sha256.Sum256([]byte(id))
	suffix := hex.EncodeToString(sum[:])[:10]
	return "veth" + suffix, "vtmp" + suffix
}

// Attach connects the container's namespace at netnsPath and returns its IPv4
// address. On failure everything done so far is undone.
func (n *nativeNetwork) Attach(ctx context.Context, id, netnsPath string, configData []byte, ports []PortMapping) (string, error) {
	config, legacy, err := parseAttachConfig(configData)
	if err != nil {
		return "", err
	}
	if legacy {
		return "", errors.New("attach container network: old network configuration; start the container again")
	}
	spec := config.Network
	_, subnet, err := net.ParseCIDR(spec.Subnet)
	if err != nil {
		return "", fmt.Errorf("network %s has an invalid subnet", spec.Name)
	}
	gateway := net.ParseIP(spec.Gateway).To4()

	ip, err := n.ipam.Allocate(spec, id, config.StaticIP)
	if err != nil {
		return "", fmt.Errorf("attach container network: %w", err)
	}
	fail := func(cause error) (string, error) {
		_ = n.removeLinks(id, netnsPath)
		_ = n.ipam.Release(spec.Name, id)
		return "", fmt.Errorf("attach container network %s: %w", spec.Name, cause)
	}

	namespace, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return fail(fmt.Errorf("open network namespace: %w", err))
	}
	defer namespace.Close()

	hostName, temporary := interfaceNames(id)
	if spec.LAN() {
		if err := createLANInterface(spec, temporary, namespace); err != nil {
			return fail(err)
		}
	} else {
		if err := createVethPair(spec, hostName, temporary, namespace); err != nil {
			return fail(err)
		}
	}
	address := &net.IPNet{IP: ip, Mask: subnet.Mask}
	if err := configureContainerSide(namespace, temporary, address, gateway); err != nil {
		return fail(err)
	}
	return ip.String(), nil
}

// createVethPair plugs a new virtual cable into the NAT network's bridge.
func createVethPair(spec NetworkSpec, hostName, temporary string, namespace netns.NsHandle) error {
	bridge, err := ensureBridge(spec)
	if err != nil {
		return err
	}
	// A leftover from a crash would make the name unavailable.
	if old, err := netlink.LinkByName(hostName); err == nil {
		_ = netlink.LinkDel(old)
	}
	veth := &netlink.Veth{
		LinkAttrs:     netlink.LinkAttrs{Name: hostName, MTU: bridge.Attrs().MTU, MasterIndex: bridge.Attrs().Index},
		PeerName:      temporary,
		PeerNamespace: netlink.NsFd(namespace),
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("create virtual cable %s: %w", hostName, err)
	}
	host, err := netlink.LinkByName(hostName)
	if err != nil {
		return fmt.Errorf("find virtual cable %s: %w", hostName, err)
	}
	// Hairpin lets the bridge send a frame back out of the port it came in
	// on, so a container can reach its own published port.
	if err := netlink.LinkSetHairpin(host, true); err != nil {
		return fmt.Errorf("enable hairpin on %s: %w", hostName, err)
	}
	if err := netlink.LinkSetUp(host); err != nil {
		return fmt.Errorf("bring up %s: %w", hostName, err)
	}
	return nil
}

// createLANInterface creates a macvlan or ipvlan interface on the network's
// parent (or VLAN) interface, directly inside the container's namespace.
func createLANInterface(spec NetworkSpec, temporary string, namespace netns.NsHandle) error {
	master, err := netlink.LinkByName(spec.Master())
	if err != nil {
		return fmt.Errorf("interface %s not found: %w", spec.Master(), err)
	}
	if err := netlink.LinkSetUp(master); err != nil {
		return fmt.Errorf("bring up %s: %w", spec.Master(), err)
	}
	attributes := netlink.LinkAttrs{Name: temporary, ParentIndex: master.Attrs().Index, Namespace: netlink.NsFd(namespace)}
	var link netlink.Link
	if spec.Driver == DriverIPvlan {
		link = &netlink.IPVlan{LinkAttrs: attributes, Mode: netlink.IPVLAN_MODE_L2}
	} else {
		// Bridge mode lets containers on the same parent talk to each other.
		link = &netlink.Macvlan{LinkAttrs: attributes, Mode: netlink.MACVLAN_MODE_BRIDGE}
	}
	if err := netlink.LinkAdd(link); err != nil {
		if errors.Is(err, syscall.EOPNOTSUPP) {
			return fmt.Errorf("create %s interface on %s: %w (the kernel has no %s support; run velod check)", spec.Driver, spec.Master(), err, spec.Driver)
		}
		return fmt.Errorf("create %s interface on %s: %w", spec.Driver, spec.Master(), err)
	}
	return nil
}

// configureContainerSide finishes the setup inside the container: rename the
// interface to eth0, give it the address, switch on eth0 and lo, and add the
// default route.
func configureContainerSide(namespace netns.NsHandle, temporary string, address *net.IPNet, gateway net.IP) error {
	handle, err := netlink.NewHandleAt(namespace)
	if err != nil {
		return fmt.Errorf("enter network namespace: %w", err)
	}
	defer handle.Close()
	link, err := handle.LinkByName(temporary)
	if err != nil {
		return fmt.Errorf("find container interface: %w", err)
	}
	if err := handle.LinkSetName(link, containerInterface); err != nil {
		return fmt.Errorf("rename container interface: %w", err)
	}
	if err := handle.AddrAdd(link, &netlink.Addr{IPNet: address}); err != nil {
		return fmt.Errorf("set address %s: %w", address, err)
	}
	if err := handle.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring up %s: %w", containerInterface, err)
	}
	if loopback, err := handle.LinkByName("lo"); err == nil {
		if err := handle.LinkSetUp(loopback); err != nil {
			return fmt.Errorf("bring up lo: %w", err)
		}
	}
	// No destination means "default route": everything not on the local
	// subnet goes to the gateway.
	if err := handle.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: gateway}); err != nil {
		return fmt.Errorf("add default route via %s: %w", gateway, err)
	}
	return nil
}

// ensureBridge creates the NAT network's bridge if needed and makes sure it
// has the gateway address and is up. It also turns on IPv4 forwarding, which
// a NAT network cannot work without.
func ensureBridge(spec NetworkSpec) (netlink.Link, error) {
	link, err := netlink.LinkByName(spec.Bridge)
	if err != nil {
		if err := netlink.LinkAdd(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: spec.Bridge}}); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("create bridge %s: %w", spec.Bridge, err)
		}
		if link, err = netlink.LinkByName(spec.Bridge); err != nil {
			return nil, fmt.Errorf("find bridge %s: %w", spec.Bridge, err)
		}
	}
	if link.Type() != "bridge" {
		return nil, fmt.Errorf("interface %s exists but is not a bridge", spec.Bridge)
	}
	_, subnet, err := net.ParseCIDR(spec.Subnet)
	if err != nil {
		return nil, fmt.Errorf("network %s has an invalid subnet", spec.Name)
	}
	gateway := &net.IPNet{IP: net.ParseIP(spec.Gateway).To4(), Mask: subnet.Mask}
	addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return nil, fmt.Errorf("read addresses of %s: %w", spec.Bridge, err)
	}
	found := false
	for _, address := range addresses {
		if address.IPNet.String() == gateway.String() {
			found = true
			continue
		}
		// An old gateway address (the network was edited) must go.
		if err := netlink.AddrDel(link, &address); err != nil {
			return nil, fmt.Errorf("remove old address %s from %s: %w", address.IPNet, spec.Bridge, err)
		}
	}
	if !found {
		if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: gateway}); err != nil {
			return nil, fmt.Errorf("set gateway address %s on %s: %w", gateway, spec.Bridge, err)
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return nil, fmt.Errorf("bring up bridge %s: %w", spec.Bridge, err)
	}
	// Forwarding lets the host route between the bridge and its uplink.
	if err := writeSysctl("net/ipv4/ip_forward", "1"); err != nil {
		return nil, err
	}
	// route_localnet lets the host use a published port via 127.0.0.1: the
	// packet is sent to the container with a loopback source address, which
	// Linux otherwise refuses to route out of a non-loopback interface.
	if err := writeSysctl("net/ipv4/conf/"+spec.Bridge+"/route_localnet", "1"); err != nil {
		return nil, err
	}
	return link, nil
}

// writeSysctl sets a kernel setting under /proc/sys (like "sysctl -w").
func writeSysctl(name, value string) error {
	path := filepath.Join("/proc/sys", name)
	if current, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(current)) == value {
		return nil
	}
	if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
		return fmt.Errorf("set kernel setting %s=%s: %w", strings.ReplaceAll(name, "/", "."), value, err)
	}
	return nil
}

// removeLinks deletes the container's interfaces: eth0 inside the namespace
// (if it still exists) and the host end of a veth pair. Missing pieces are
// fine.
func (n *nativeNetwork) removeLinks(id, netnsPath string) error {
	var problems []error
	hostName, temporary := interfaceNames(id)
	if netnsPath != "" {
		if namespace, err := netns.GetFromPath(netnsPath); err == nil {
			if handle, err := netlink.NewHandleAt(namespace); err == nil {
				for _, name := range []string{containerInterface, temporary} {
					if link, err := handle.LinkByName(name); err == nil {
						if err := handle.LinkDel(link); err != nil {
							problems = append(problems, fmt.Errorf("delete %s in container: %w", name, err))
						}
					}
				}
				handle.Close()
			}
			namespace.Close()
		}
	}
	if link, err := netlink.LinkByName(hostName); err == nil {
		if err := netlink.LinkDel(link); err != nil {
			problems = append(problems, fmt.Errorf("delete %s: %w", hostName, err))
		}
	}
	return errors.Join(problems...)
}

// Detach releases the container's interfaces, address and published ports.
func (n *nativeNetwork) Detach(ctx context.Context, id, netnsPath string, configData []byte, _ []PortMapping) error {
	config, _, err := parseAttachConfig(configData)
	if err != nil {
		return err
	}
	// Old (CNI) attachments are cleaned up the same way: their interfaces are
	// removed and their address released. Port rules an old version left in
	// iptables disappear on the next reboot.
	linkErr := n.removeLinks(id, netnsPath)
	ipamErr := n.ipam.Release(config.Network.Name, id)
	firewallErr := n.forgetContainer(id)
	if err := errors.Join(linkErr, ipamErr, firewallErr); err != nil {
		return fmt.Errorf("detach container network: %w", err)
	}
	return nil
}

// forgetContainer removes a container's published ports from the firewall.
func (n *nativeNetwork) forgetContainer(id string) error {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	if n.plan == nil {
		return nil
	}
	before := len(n.plan.Published)
	n.plan.Published = slices.DeleteFunc(n.plan.Published, func(port PublishedPort) bool { return port.Container == id })
	if len(n.plan.Published) == before {
		return nil
	}
	return n.applyLocked(context.Background(), false)
}

// PrepareHost creates the bridge of a NAT network, or checks the parent NIC
// of a LAN network and creates its VLAN sub-interface when needed.
func (n *nativeNetwork) PrepareHost(spec NetworkSpec) error {
	if !spec.LAN() {
		_, err := ensureBridge(spec)
		return err
	}
	return prepareLANParent(spec)
}

// prepareLANParent checks the parent NIC and creates the VLAN interface.
func prepareLANParent(spec NetworkSpec) error {
	parent, err := netlink.LinkByName(spec.Parent)
	if err != nil {
		return fmt.Errorf("parent interface %s not found on this host: %w", spec.Parent, err)
	}
	if spec.VLAN == 0 {
		return nil
	}
	name := spec.Master()
	if existing, err := netlink.LinkByName(name); err == nil {
		// The name is taken. Use it only if it really is this VLAN on this parent.
		vlan, ok := existing.(*netlink.Vlan)
		if !ok || vlan.ParentIndex != parent.Attrs().Index || vlan.VlanId != spec.VLAN {
			return fmt.Errorf("interface %s already exists but is not VLAN %d on %s", name, spec.VLAN, spec.Parent)
		}
		return netlink.LinkSetUp(existing)
	}
	// Equivalent to: ip link add link <parent> name <name> type vlan id <vlan>
	link := &netlink.Vlan{LinkAttrs: netlink.LinkAttrs{Name: name, ParentIndex: parent.Attrs().Index}, VlanId: spec.VLAN}
	if err := netlink.LinkAdd(link); err != nil {
		return fmt.Errorf("create VLAN interface %s (is the 8021q kernel module available?): %w", name, err)
	}
	// The alias marks the interface as ours (see vlanAlias).
	if err := netlink.LinkSetAlias(link, vlanAlias); err != nil {
		return fmt.Errorf("label VLAN interface %s: %w", name, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring up VLAN interface %s: %w", name, err)
	}
	return nil
}

// RemoveHost deletes the bridge (NAT) or the VLAN interface VeloOS created
// (LAN), plus the network's address records. Missing pieces are not an error.
func (n *nativeNetwork) RemoveHost(spec NetworkSpec, removeVLAN bool) error {
	var problems []error
	switch {
	case !spec.LAN() && strings.HasPrefix(spec.Bridge, bridgePrefix):
		if link, err := netlink.LinkByName(spec.Bridge); err == nil && link.Type() == "bridge" {
			if err := netlink.LinkDel(link); err != nil {
				problems = append(problems, fmt.Errorf("delete bridge %s: %w", spec.Bridge, err))
			}
		}
	case spec.LAN() && spec.VLAN != 0 && removeVLAN:
		if link, err := netlink.LinkByName(spec.Master()); err == nil && link.Attrs().Alias == vlanAlias {
			if err := netlink.LinkDel(link); err != nil {
				problems = append(problems, fmt.Errorf("delete VLAN interface %s: %w", spec.Master(), err))
			}
		}
	}
	if err := n.ipam.ForgetNetwork(spec.Name); err != nil {
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// SyncIsolation makes the firewall match plan, and records the addresses the
// plan lists as taken (this matters after an upgrade, when containers were
// attached by an older version).
func (n *nativeNetwork) SyncIsolation(ctx context.Context, plan IsolationPlan) error {
	var problems []error
	for _, address := range plan.Addresses {
		if err := n.ipam.Reserve(address.Network, address.Container, address.IP); err != nil {
			problems = append(problems, err)
		}
	}
	n.mutex.Lock()
	defer n.mutex.Unlock()
	copied := plan
	n.plan = &copied
	if err := n.applyLocked(ctx, true); err != nil {
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// applyLocked writes the firewall table for n.plan. With compat it also
// makes sure other firewalls let the bridges through. Caller holds n.mutex.
func (n *nativeNetwork) applyLocked(ctx context.Context, compat bool) error {
	rules, err := hostRules(*n.plan)
	if err != nil {
		return err
	}
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	if err := replaceTable(conn, hostChains(), rules); err != nil {
		return err
	}
	if compat {
		n.foreignChange.Store(false)
		n.lastCompat = time.Now()
		return n.ensureCompat(ctx, conn)
	}
	return nil
}

// compatDueLocked reports whether the compatibility steps should be checked
// now, and if so records the check. Caller holds n.mutex.
func (n *nativeNetwork) compatDueLocked(now time.Time) bool {
	since := now.Sub(n.lastCompat)
	if since < compatInterval && (since < compatMinInterval || !n.foreignChange.Load()) {
		return false
	}
	// Cleared before the check runs, so changes made during it count again.
	n.foreignChange.Store(false)
	n.lastCompat = now
	return true
}

// ensureCompat asks Docker's/ufw's iptables and firewalld to let VeloOS's
// bridges through (see netcompat.go).
func (n *nativeNetwork) ensureCompat(ctx context.Context, conn *nftables.Conn) error {
	var bridges []string
	for _, network := range n.plan.NATNetworks {
		bridges = append(bridges, network.Bridge)
	}
	if len(bridges) == 0 {
		return nil
	}
	var problems []error
	if iptablesForwardDrops(conn, n.compat.root) {
		if err := n.compat.ensureIptables(ctx); err != nil {
			problems = append(problems, fmt.Errorf("allow container traffic in iptables (Docker/ufw): %w", err))
		}
	}
	if n.compat.firewalldRunning(ctx) {
		if err := n.compat.ensureFirewalld(ctx, bridges); err != nil {
			problems = append(problems, fmt.Errorf("add container bridges to firewalld's trusted zone: %w", err))
		}
	}
	return errors.Join(problems...)
}

// Repair puts the firewall back if another program removed or changed it,
// for example "firewall-cmd --reload" or "nft flush ruleset". The supervisor
// calls it every few seconds; when nothing changed it only reads.
func (n *nativeNetwork) Repair(ctx context.Context) (bool, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	if n.plan == nil {
		return false, nil // nothing installed yet
	}
	rules, err := hostRules(*n.plan)
	if err != nil {
		return false, err
	}
	conn, err := nftables.New()
	if err != nil {
		return false, fmt.Errorf("open nftables: %w", err)
	}
	if !tableIntact(conn, hostChains(), rules) {
		if err := n.applyLocked(ctx, true); err != nil {
			return true, err
		}
		return true, nil
	}
	if n.compatDueLocked(time.Now()) {
		return false, n.ensureCompat(ctx, conn)
	}
	return false, nil
}

// IsolateContainer replaces the firewall table inside a LAN container's
// namespace. The container has no CAP_NET_ADMIN, so it cannot change it.
func (n *nativeNetwork) IsolateContainer(_ context.Context, netnsPath string, blocked []string) error {
	namespace, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return fmt.Errorf("open network namespace: %w", err)
	}
	defer namespace.Close()
	conn, err := nftables.New(nftables.WithNetNSFd(int(namespace)))
	if err != nil {
		return fmt.Errorf("open nftables in container: %w", err)
	}
	if err := deleteTable(conn, nftables.TableFamilyINet, firewallTable); err != nil {
		return fmt.Errorf("remove old container firewall table: %w", err)
	}
	rules, err := containerRules(blocked)
	if err != nil {
		return err
	}
	return replaceTable(conn, containerChains(), rules)
}
