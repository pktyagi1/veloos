// This file defines VeloOS "networks": virtual switches that
// connect containers. It is plain data, validation and configuration
// generation; it never changes the host, so everything here is unit tested.
//
// How common virtualization networking ideas map onto Linux:
//
//	Virtualization concept           VeloOS
//	-------------------------------  ----------------------------------------
//	internal virtual switch          NAT network: a Linux bridge (velo0, velo1,
//	                                 ...) with a private subnet. Containers
//	                                 reach the internet through the host (NAT)
//	                                 and can publish ports on the host.
//	switch with a physical uplink    LAN network: containers get addresses on
//	                                 the real network behind a host NIC
//	                                 ("parent"), like VMs do. Two drivers:
//	                                   macvlan - each container has its own MAC
//	                                   ipvlan  - containers share the parent's
//	                                             MAC (works on most Wi-Fi)
//	VLAN ID on a switch port         VLAN: velod creates a tagged sub-interface
//	                                 (e.g. eth0.20) and uses it as the parent.
//	DHCP scope / IP pool             range_start..range_end: addresses handed
//	                                 out automatically.
//	static IP in the guest OS        A container's static_ip, which must lie in
//	                                 the subnet but OUTSIDE the pool, so it can
//	                                 never clash with an automatic address.
//
// Definitions are saved in networks.json in velod's data directory.
package runtime

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

// Network drivers ("switch types").
const (
	DriverNAT     = "nat"     // private bridge with NAT and published ports
	DriverMacvlan = "macvlan" // on the LAN, one MAC address per container
	DriverIPvlan  = "ipvlan"  // on the LAN, sharing the parent's MAC address
)

const (
	// DefaultNetwork is created automatically and cannot be deleted. New
	// containers use it unless they choose another network (or "none").
	DefaultNetwork = "default"
	// DefaultSubnet is the default network's subnet on first start.
	DefaultSubnet = "10.42.0.0/24"
	// defaultBridge keeps the bridge name used before named networks existed,
	// so containers that are already running keep working after an upgrade.
	defaultBridge = "velo0"
	// bridgePrefix names the bridges of NAT networks: velo0, velo1, ...
	bridgePrefix = "velo"

	maxNetworks = 32
	maxVLAN     = 4094
	// Linux interface names are at most 15 characters long.
	maxInterfaceName = 15
)

// reservedNetworkNames cannot be used for networks: "none" is the isolated
// mode, "bridge" is the old name of the default network, "host" is Docker's
// host networking, which VeloOS does not offer.
var reservedNetworkNames = map[string]bool{NetworkNone: true, legacyBridgeNetwork: true, "host": true}

// networkNamePattern: short, lowercase, safe in file names and interface comments.
var networkNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// interfacePattern matches Linux interface names such as eth0, enp3s0 or bond0.
var interfacePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,14}$`)

// NetworkSpec is one network as the user defines it (and as networks.json
// stores it).
type NetworkSpec struct {
	Name       string `json:"name"`             // e.g. "default", "backend", "office-lan"
	Driver     string `json:"driver"`           // DriverNAT, DriverMacvlan or DriverIPvlan
	Subnet     string `json:"subnet"`           // IPv4 CIDR, e.g. 10.42.0.0/24
	Gateway    string `json:"gateway"`          // NAT: the bridge's address (default: first address); LAN: your router
	RangeStart string `json:"range_start"`      // first address of the automatic pool
	RangeEnd   string `json:"range_end"`        // last address of the automatic pool
	Parent     string `json:"parent,omitempty"` // LAN only: host NIC, e.g. eth0
	VLAN       int    `json:"vlan,omitempty"`   // LAN only: 802.1Q VLAN ID, 0 = untagged
	// Bridge is the host bridge of a NAT network. velod assigns it; values
	// sent by clients are ignored.
	Bridge string `json:"bridge,omitempty"`
}

// LAN reports whether containers on this network sit on the physical network.
func (spec NetworkSpec) LAN() bool {
	return spec.Driver == DriverMacvlan || spec.Driver == DriverIPvlan
}

// Master is the host interface a LAN network's containers attach to: the
// parent itself, or its VLAN sub-interface.
func (spec NetworkSpec) Master() string {
	if spec.VLAN == 0 {
		return spec.Parent
	}
	return vlanLinkName(spec.Parent, spec.VLAN)
}

// ValidateNetwork checks a network definition without looking at the host or
// at other networks. The HTTP layer uses it to reject mistakes early.
func ValidateNetwork(spec NetworkSpec) error {
	_, err := spec.normalize()
	return err
}

// normalize validates the spec and returns it in its canonical form: the
// subnet in network form (10.42.0.0/24, not 10.42.0.7/24) and defaults filled.
func (spec NetworkSpec) normalize() (NetworkSpec, error) {
	if !networkNamePattern.MatchString(spec.Name) || reservedNetworkNames[spec.Name] {
		return spec, fmt.Errorf("network name must start with a lowercase letter, contain only lowercase letters, digits or hyphens (maximum 31 characters), and not be none, bridge or host")
	}
	minimumPrefix := 16 // NAT: up to 65 534 containers is plenty
	switch spec.Driver {
	case DriverNAT:
	case DriverMacvlan, DriverIPvlan:
		minimumPrefix = 8 // company LANs can be large
	default:
		return spec, fmt.Errorf("network type must be %q, %q or %q", DriverNAT, DriverMacvlan, DriverIPvlan)
	}

	_, subnet, err := net.ParseCIDR(spec.Subnet)
	if err != nil || subnet.IP.To4() == nil {
		return spec, fmt.Errorf("subnet %q must be an IPv4 CIDR such as 10.42.0.0/24", spec.Subnet)
	}
	if prefix, _ := subnet.Mask.Size(); prefix < minimumPrefix || prefix > 28 {
		return spec, fmt.Errorf("subnet %q must be between /%d and /28", spec.Subnet, minimumPrefix)
	}
	spec.Subnet = subnet.String()
	first, last := usableRange(subnet)

	// Gateway: NAT networks default to the first address; LAN networks must
	// name the real router, because velod cannot guess it.
	if spec.Gateway == "" {
		if spec.LAN() {
			return spec, errors.New("gateway is required for LAN networks: enter your router's address")
		}
		spec.Gateway = uint32ToIP(first).String()
	}
	gateway, err := addressInSubnet("gateway", spec.Gateway, first, last)
	if err != nil {
		return spec, err
	}
	spec.Gateway = uint32ToIP(gateway).String()

	// Pool: NAT networks default to the lower half of the subnet, so the upper
	// half is free for static addresses. A LAN pool must be chosen by the user,
	// outside the router's own DHCP range.
	if spec.RangeStart == "" && spec.RangeEnd == "" {
		if spec.LAN() {
			return spec, errors.New("an IP pool (range start and end) is required for LAN networks; pick addresses your router's DHCP server does not hand out")
		}
		start, end := defaultPool(first, last)
		spec.RangeStart, spec.RangeEnd = uint32ToIP(start).String(), uint32ToIP(end).String()
	}
	if spec.RangeStart == "" || spec.RangeEnd == "" {
		return spec, errors.New("set both the start and the end of the IP pool, or neither")
	}
	start, err := addressInSubnet("pool start", spec.RangeStart, first, last)
	if err != nil {
		return spec, err
	}
	end, err := addressInSubnet("pool end", spec.RangeEnd, first, last)
	if err != nil {
		return spec, err
	}
	if start > end {
		return spec, errors.New("the IP pool must start at or before its end")
	}
	spec.RangeStart, spec.RangeEnd = uint32ToIP(start).String(), uint32ToIP(end).String()

	if spec.LAN() {
		if !interfacePattern.MatchString(spec.Parent) {
			return spec, errors.New("LAN networks need a parent interface (the host NIC), e.g. eth0")
		}
		if spec.VLAN < 0 || spec.VLAN > maxVLAN {
			return spec, fmt.Errorf("VLAN ID must be between 1 and %d, or 0 for untagged", maxVLAN)
		}
		spec.Bridge = ""
	} else if spec.Parent != "" || spec.VLAN != 0 {
		return spec, errors.New("parent interface and VLAN only apply to LAN networks")
	}
	return spec, nil
}

// checkStaticIP verifies that a container's static address fits the network:
// inside the subnet, not the gateway, and outside the automatic pool.
func checkStaticIP(spec NetworkSpec, text string) error {
	_, subnet, err := net.ParseCIDR(spec.Subnet)
	if err != nil {
		return fmt.Errorf("network %s has an invalid subnet", spec.Name)
	}
	first, last := usableRange(subnet)
	address, err := addressInSubnet("static IP", text, first, last)
	if err != nil {
		return fmt.Errorf("%w of network %s (%s)", err, spec.Name, spec.Subnet)
	}
	if uint32ToIP(address).String() == spec.Gateway {
		return fmt.Errorf("static IP %s is the gateway of network %s", text, spec.Name)
	}
	start, end := ipToUint32(net.ParseIP(spec.RangeStart)), ipToUint32(net.ParseIP(spec.RangeEnd))
	if address >= start && address <= end {
		return fmt.Errorf("static IP %s is inside the automatic pool %s-%s of network %s; choose an address outside the pool", text, spec.RangeStart, spec.RangeEnd, spec.Name)
	}
	return nil
}

// subnetsOverlap reports whether two IPv4 CIDRs share any address.
func subnetsOverlap(a, b string) bool {
	_, first, errA := net.ParseCIDR(a)
	_, second, errB := net.ParseCIDR(b)
	return errA == nil && errB == nil && (first.Contains(second.IP) || second.Contains(first.IP))
}

// ---- IPv4 arithmetic -------------------------------------------------------
// IPv4 addresses are 32-bit numbers, so ranges are easiest to handle as uint32.

func ipToUint32(ip net.IP) uint32 {
	if four := ip.To4(); four != nil {
		return binary.BigEndian.Uint32(four)
	}
	return 0
}

func uint32ToIP(value uint32) net.IP {
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, value)
	return ip
}

// usableRange returns the first and last host address of a subnet. The very
// first (network) and last (broadcast) addresses cannot be used by hosts.
func usableRange(subnet *net.IPNet) (first, last uint32) {
	network := ipToUint32(subnet.IP)
	ones, bits := subnet.Mask.Size()
	broadcast := network | (1<<(bits-ones) - 1)
	return network + 1, broadcast - 1
}

// defaultPool is the lower half of the usable range, without the first
// address (normally the gateway). For a /24: .2 to .127.
func defaultPool(first, last uint32) (start, end uint32) {
	return first + 1, first + (last-first)/2
}

// addressInSubnet parses an IPv4 address and checks it is a usable address
// between first and last.
func addressInSubnet(label, text string, first, last uint32) (uint32, error) {
	ip := net.ParseIP(text)
	if ip == nil || ip.To4() == nil {
		return 0, fmt.Errorf("%s %q must be an IPv4 address", label, text)
	}
	value := ipToUint32(ip)
	if value < first || value > last {
		return 0, fmt.Errorf("%s %s must be a usable address inside the subnet", label, text)
	}
	return value, nil
}

// vlanLinkName names the VLAN sub-interface for a parent, e.g. eth0.20. Long
// parent names are shortened so the result fits Linux's 15-character limit;
// prepareVLAN checks that an existing interface really belongs to the parent.
func vlanLinkName(parent string, vlan int) string {
	suffix := fmt.Sprintf(".%d", vlan)
	if len(parent)+len(suffix) > maxInterfaceName {
		parent = parent[:maxInterfaceName-len(suffix)]
	}
	return parent + suffix
}

// nextBridge picks the lowest free bridge name (velo0, velo1, ...).
func nextBridge(specs []NetworkSpec) string {
	used := map[string]bool{}
	for _, spec := range specs {
		used[spec.Bridge] = true
	}
	for number := 0; ; number++ {
		if name := fmt.Sprintf("%s%d", bridgePrefix, number); !used[name] {
			return name
		}
	}
}

// ---- networks.json ---------------------------------------------------------

// networkFile is the on-disk format. The version allows future migrations.
type networkFile struct {
	Version  int           `json:"version"`
	Networks []NetworkSpec `json:"networks"`
}

const networkFileVersion = 1

// loadNetworks reads networks.json. If it does not exist yet (first start or
// an upgrade), it is created with the default network.
func loadNetworks(path, defaultSubnet string) ([]NetworkSpec, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if defaultSubnet == "" {
			defaultSubnet = DefaultSubnet
		}
		spec, err := NetworkSpec{Name: DefaultNetwork, Driver: DriverNAT, Subnet: defaultSubnet, Bridge: defaultBridge}.normalize()
		if err != nil {
			return nil, fmt.Errorf("default network: %w", err)
		}
		spec.Bridge = defaultBridge
		specs := []NetworkSpec{spec}
		return specs, saveNetworks(path, specs)
	}
	if err != nil {
		return nil, fmt.Errorf("read networks: %w", err)
	}
	var file networkFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("read networks from %s: %w", path, err)
	}
	if file.Version < 0 || file.Version > networkFileVersion {
		return nil, fmt.Errorf("unsupported networks version %d in %s", file.Version, path)
	}
	for index, spec := range file.Networks {
		normalized, err := spec.normalize()
		if err != nil {
			return nil, fmt.Errorf("network %q in %s: %w", spec.Name, path, err)
		}
		normalized.Bridge = spec.Bridge
		file.Networks[index] = normalized
	}
	return file.Networks, nil
}

// saveNetworks writes networks.json atomically: a temporary file is written
// and synced first, then renamed over the old one. A crash in the middle can
// therefore never leave a half-written file behind.
func saveNetworks(path string, specs []NetworkSpec) error {
	sorted := append([]NetworkSpec(nil), specs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	data, err := json.MarshalIndent(networkFile{Version: networkFileVersion, Networks: sorted}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode networks: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".networks-*.json")
	if err != nil {
		return fmt.Errorf("save networks: %w", err)
	}
	defer os.Remove(temporary.Name()) // no effect after a successful rename
	_, writeErr := temporary.Write(append(data, '\n'))
	syncErr := temporary.Sync()
	closeErr := temporary.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("save networks: %w", err)
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return fmt.Errorf("save networks: %w", err)
	}
	return nil
}
