// This file owns VeloOS's firewall rules. It replaces the nft/iptables
// commands and the CNI "portmap", "bridge ipMasq" and "firewall" plugins.
//
// All rules live in ONE nftables table, "ip veloos", that only VeloOS writes.
// The rules are built here as Go values and sent to the kernel over netlink
// (the same interface the nft tool uses), so no external program, version or
// output format can break them. Every change replaces the whole table in one
// atomic transaction: the kernel switches from the old rules to the new ones
// in a single step, so there is never a moment with half the rules.
//
// You can look at the result on a host with:  sudo nft list table ip veloos
// Every rule carries a comment that says what it is for.
//
// The table has these chains:
//
//	forward      (filter, before the usual filters) keeps networks apart:
//	             - traffic to a published port is allowed from anywhere
//	             - one NAT bridge may not forward to another NAT bridge
//	             - NAT containers may not reach addresses of LAN networks
//	postrouting  (source NAT) lets NAT containers reach the internet through
//	             the host's address ("masquerade"), and fixes the replies of
//	             published ports used from the same network or from the host
//	prerouting   (destination NAT) sends traffic for published ports to the
//	output       container; "output" covers connections made on the host itself
//	published    the list of published ports, used by both chains above
package runtime

import (
	"encoding/binary"
	"fmt"
	"net"
	"sort"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/google/nftables/userdata"
	"golang.org/x/sys/unix"
)

// firewallTable is the name of VeloOS's nftables table (on the host, and
// inside each LAN container's own network namespace).
const firewallTable = "veloos"

// The chains of the host table.
const (
	chainForward     = "forward"
	chainPostrouting = "postrouting"
	chainPrerouting  = "prerouting"
	chainOutput      = "output"
	chainPublished   = "published"
)

// The chains inside a LAN container's namespace.
const (
	chainIncoming = "incoming"
	chainOutgoing = "outgoing"
)

// ipsDestinationNAT is the conntrack status bit "this connection was
// destination-NATed", i.e. it arrived on a published port.
const ipsDestinationNAT = 1 << 5

// plannedRule is one rule before it is sent to the kernel.
type plannedRule struct {
	chain   string
	comment string // shown by "nft list"; also used by tests
	exprs   []expr.Any
}

// plannedChain is one chain of the table.
type plannedChain struct {
	name     string
	kind     nftables.ChainType
	hook     *nftables.ChainHook // nil for a regular chain that is only jumped to
	priority *nftables.ChainPriority
}

// hostChains are the chains of the host table, in creation order.
func hostChains() []plannedChain {
	return []plannedChain{
		// -10 runs before the usual filter chains (priority 0) of ufw,
		// firewalld or iptables, so isolation is decided first.
		{chainForward, nftables.ChainTypeFilter, nftables.ChainHookForward, nftables.ChainPriorityRef(-10)},
		{chainPostrouting, nftables.ChainTypeNAT, nftables.ChainHookPostrouting, nftables.ChainPriorityNATSource},
		{chainPrerouting, nftables.ChainTypeNAT, nftables.ChainHookPrerouting, nftables.ChainPriorityNATDest},
		{chainOutput, nftables.ChainTypeNAT, nftables.ChainHookOutput, nftables.ChainPriorityNATDest},
		{chainPublished, nftables.ChainTypeNAT, nil, nil},
	}
}

// containerChains are the chains inside a LAN container's namespace.
func containerChains() []plannedChain {
	return []plannedChain{
		{chainIncoming, nftables.ChainTypeFilter, nftables.ChainHookInput, nftables.ChainPriorityRef(-10)},
		{chainOutgoing, nftables.ChainTypeFilter, nftables.ChainHookOutput, nftables.ChainPriorityRef(-10)},
	}
}

// hostRules turns a plan into the rules of the host table. It is a pure
// function: same plan, same rules, in the same order.
func hostRules(plan IsolationPlan) ([]plannedRule, error) {
	var rules []plannedRule
	add := func(chain, comment string, exprs ...[]expr.Any) {
		var all []expr.Any
		for _, part := range exprs {
			all = append(all, part...)
		}
		rules = append(rules, plannedRule{chain: chain, comment: comment, exprs: all})
	}
	networks := append([]NATNetwork(nil), plan.NATNetworks...)
	sort.Slice(networks, func(i, j int) bool { return networks[i].Bridge < networks[j].Bridge })

	// ---- forward: isolation -------------------------------------------
	if len(networks) > 0 {
		// A published port is public by definition: anyone who can reach the
		// host may use it, including containers on other networks.
		add(chainForward, "published ports may be used from any network", ctDestinationNATed(), verdict(expr.VerdictAccept))
	}
	if len(networks) >= 2 {
		for _, network := range networks {
			add(chainForward, fmt.Sprintf("network %s: no traffic to other VeloOS networks", network.Name),
				matchInterface(expr.MetaKeyIIFNAME, network.Bridge),
				matchInterfacePrefix(expr.MetaKeyOIFNAME, bridgePrefix),
				notInterface(expr.MetaKeyOIFNAME, network.Bridge),
				verdict(expr.VerdictDrop))
		}
	}
	if len(networks) > 0 {
		for _, address := range plan.LANAddresses {
			match, err := matchAddressOrRange(16, address)
			if err != nil {
				return nil, err
			}
			add(chainForward, "NAT networks may not reach LAN network address "+address,
				matchInterfacePrefix(expr.MetaKeyIIFNAME, bridgePrefix), match, verdict(expr.VerdictDrop))
		}
	}

	// ---- postrouting: source NAT ---------------------------------------
	for _, network := range networks {
		_, subnet, err := net.ParseCIDR(network.Subnet)
		if err != nil {
			return nil, fmt.Errorf("network %s: invalid subnet %q", network.Name, network.Subnet)
		}
		add(chainPostrouting, fmt.Sprintf("network %s: internet access through the host's address", network.Name),
			matchSubnet(12, subnet, true), matchSubnet(16, subnet, false), []expr.Any{&expr.Masq{}})
		add(chainPostrouting, fmt.Sprintf("network %s: a container may use a published port of its own network", network.Name),
			matchInterface(expr.MetaKeyOIFNAME, network.Bridge), ctDestinationNATed(), matchSubnet(12, subnet, true), []expr.Any{&expr.Masq{}})
		add(chainPostrouting, fmt.Sprintf("network %s: the host may use published ports via 127.0.0.1", network.Name),
			matchInterface(expr.MetaKeyOIFNAME, network.Bridge), matchSubnet(12, loopbackNetwork, true), []expr.Any{&expr.Masq{}})
	}

	// ---- prerouting / output / published: published ports ---------------
	if len(plan.Published) > 0 {
		for _, chain := range []string{chainPrerouting, chainOutput} {
			add(chain, "traffic for this host goes through the published ports", destinationIsLocal(), jump(chainPublished))
		}
	}
	published := append([]PublishedPort(nil), plan.Published...)
	sort.Slice(published, func(i, j int) bool {
		if published[i].HostPort != published[j].HostPort {
			return published[i].HostPort < published[j].HostPort
		}
		return published[i].Protocol < published[j].Protocol
	})
	for _, port := range published {
		exprs, err := publishedPortExprs(port)
		if err != nil {
			return nil, err
		}
		host := port.HostIP
		if host == "" || host == "0.0.0.0" {
			host = "*"
		}
		comment := fmt.Sprintf("container %s: %s:%d/%s -> %s:%d", port.Container, host, port.HostPort, protocolName(port.Protocol), port.IP, port.ContainerPort)
		add(chainPublished, comment, exprs)
	}
	return rules, nil
}

// containerRules are the rules inside one LAN container: nothing in from or
// out to the blocked subnets (the other VeloOS networks).
func containerRules(blocked []string) ([]plannedRule, error) {
	var rules []plannedRule
	for _, text := range blocked {
		_, subnet, err := net.ParseCIDR(text)
		if err != nil {
			return nil, fmt.Errorf("invalid subnet %q", text)
		}
		rules = append(rules,
			plannedRule{chain: chainIncoming, comment: "other VeloOS network " + text, exprs: append(matchSubnet(12, subnet, true), verdict(expr.VerdictDrop)...)},
			plannedRule{chain: chainOutgoing, comment: "other VeloOS network " + text, exprs: append(matchSubnet(16, subnet, true), verdict(expr.VerdictDrop)...)},
		)
	}
	return rules, nil
}

// replaceTable sends one transaction that deletes the old table (if any) and
// creates the new one with its chains and rules. Either everything is applied
// or nothing is.
func replaceTable(conn *nftables.Conn, chains []plannedChain, rules []plannedRule) error {
	table := &nftables.Table{Family: nftables.TableFamilyIPv4, Name: firewallTable}
	// Adding first makes sure the delete never fails on a missing table.
	conn.AddTable(table)
	conn.DelTable(table)
	conn.AddTable(table)
	created := map[string]*nftables.Chain{}
	for _, planned := range chains {
		chain := &nftables.Chain{Name: planned.name, Table: table, Type: planned.kind, Hooknum: planned.hook, Priority: planned.priority}
		if planned.hook != nil {
			accept := nftables.ChainPolicyAccept
			chain.Policy = &accept
		}
		created[planned.name] = conn.AddChain(chain)
	}
	for _, rule := range rules {
		conn.AddRule(&nftables.Rule{
			Table:    table,
			Chain:    created[rule.chain],
			Exprs:    rule.exprs,
			UserData: userdata.AppendString(nil, userdata.TypeComment, rule.comment),
		})
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("install firewall rules (is nf_tables available in this kernel?): %w", err)
	}
	return nil
}

// deleteTable removes a table if it exists (used to clean up old versions).
func deleteTable(conn *nftables.Conn, family nftables.TableFamily, name string) error {
	if _, err := conn.ListTableOfFamily(name, family); err != nil {
		return nil // not there
	}
	conn.DelTable(&nftables.Table{Family: family, Name: name})
	return conn.Flush()
}

// tableIntact reports whether the host table still has exactly the expected
// number of rules in every chain. Another program may have deleted the table
// (firewalld does on reload, "nft flush ruleset" does too) or some rules.
func tableIntact(conn *nftables.Conn, chains []plannedChain, rules []plannedRule) bool {
	table, err := conn.ListTableOfFamily(firewallTable, nftables.TableFamilyIPv4)
	if err != nil {
		return false
	}
	expected := map[string]int{}
	for _, rule := range rules {
		expected[rule.chain]++
	}
	for _, chain := range chains {
		found, err := conn.GetRules(table, &nftables.Chain{Name: chain.name, Table: table})
		if err != nil || len(found) != expected[chain.name] {
			return false
		}
	}
	return true
}

// ---- Expression helpers ----------------------------------------------------
// nftables rules are small programs: load a value into a register, compare
// it, and finally give a verdict. These helpers build the common pieces.

// loopbackNetwork is 127.0.0.0/8.
var loopbackNetwork = &net.IPNet{IP: net.IPv4(127, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)}

// interfaceName pads a name to the kernel's 16-byte interface name field.
func interfaceName(name string) []byte {
	data := make([]byte, 16)
	copy(data, name)
	return data
}

// matchInterface: the incoming (IIFNAME) or outgoing (OIFNAME) interface is name.
func matchInterface(key expr.MetaKey, name string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: interfaceName(name)},
	}
}

// notInterface: the interface is NOT name.
func notInterface(key expr.MetaKey, name string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: interfaceName(name)},
	}
}

// matchInterfacePrefix: the interface name starts with prefix (nft: "velo*").
// Comparing fewer bytes than the register holds compares just the prefix.
func matchInterfacePrefix(key expr.MetaKey, prefix string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte(prefix)},
	}
}

// matchSubnet compares the IPv4 source (offset 12) or destination (offset
// 16) address with a subnet. inside false means "not in the subnet".
func matchSubnet(offset uint32, subnet *net.IPNet, inside bool) []expr.Any {
	op := expr.CmpOpEq
	if !inside {
		op = expr.CmpOpNeq
	}
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: 4},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: []byte(subnet.Mask), Xor: make([]byte, 4)},
		&expr.Cmp{Op: op, Register: 1, Data: subnet.IP.To4()},
	}
}

// matchAddressOrRange matches an address ("192.168.1.50") or an inclusive
// range ("192.168.1.200-192.168.1.220") at the given header offset.
func matchAddressOrRange(offset uint32, text string) ([]expr.Any, error) {
	first, last, err := parseAddressRange(text)
	if err != nil {
		return nil, err
	}
	load := &expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: 4}
	if first.Equal(last) {
		return []expr.Any{load, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: first}}, nil
	}
	return []expr.Any{load, &expr.Range{Op: expr.CmpOpEq, Register: 1, FromData: first, ToData: last}}, nil
}

// parseAddressRange reads "a" or "a-b" into two IPv4 addresses.
func parseAddressRange(text string) (net.IP, net.IP, error) {
	var firstText, lastText = text, text
	for index := 0; index < len(text); index++ {
		if text[index] == '-' {
			firstText, lastText = text[:index], text[index+1:]
			break
		}
	}
	first, last := net.ParseIP(firstText).To4(), net.ParseIP(lastText).To4()
	if first == nil || last == nil || ipToUint32(first) > ipToUint32(last) {
		return nil, nil, fmt.Errorf("invalid address or range %q", text)
	}
	return first, last, nil
}

// ctDestinationNATed: the connection arrived on a published port.
func ctDestinationNATed() []expr.Any {
	mask := binaryutil.NativeEndian.PutUint32(ipsDestinationNAT)
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeySTATUS},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: make([]byte, 4)},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: make([]byte, 4)},
	}
}

// destinationIsLocal: the packet is addressed to one of the host's own
// addresses (nft: fib daddr type local).
func destinationIsLocal() []expr.Any {
	return []expr.Any{
		&expr.Fib{Register: 1, FlagDADDR: true, ResultADDRTYPE: true},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(unix.RTN_LOCAL)},
	}
}

func verdict(kind expr.VerdictKind) []expr.Any { return []expr.Any{&expr.Verdict{Kind: kind}} }

func jump(chain string) []expr.Any {
	return []expr.Any{&expr.Verdict{Kind: expr.VerdictJump, Chain: chain}}
}

// protocolName returns "tcp" or "udp" ("" means tcp).
func protocolName(protocol string) string {
	if protocol == "udp" {
		return "udp"
	}
	return "tcp"
}

// publishedPortExprs: [ip daddr HOST] PROTO dport HOSTPORT dnat to IP:PORT.
func publishedPortExprs(port PublishedPort) ([]expr.Any, error) {
	target := net.ParseIP(port.IP).To4()
	if target == nil {
		return nil, fmt.Errorf("container %s has no IPv4 address for its published port", port.Container)
	}
	var exprs []expr.Any
	if port.HostIP != "" && port.HostIP != "0.0.0.0" {
		host := net.ParseIP(port.HostIP).To4()
		if host == nil {
			return nil, fmt.Errorf("container %s: invalid host IP %q", port.Container, port.HostIP)
		}
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: host})
	}
	protocol := byte(unix.IPPROTO_TCP)
	if port.Protocol == "udp" {
		protocol = unix.IPPROTO_UDP
	}
	hostPort := make([]byte, 2)
	binary.BigEndian.PutUint16(hostPort, port.HostPort)
	containerPort := make([]byte, 2)
	binary.BigEndian.PutUint16(containerPort, port.ContainerPort)
	exprs = append(exprs,
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{protocol}},
		// The destination port is bytes 2-3 of both the TCP and UDP header.
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: hostPort},
		&expr.Immediate{Register: 1, Data: target},
		&expr.Immediate{Register: 2, Data: containerPort},
		&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
	)
	return exprs, nil
}
