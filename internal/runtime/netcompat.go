// This file makes VeloOS work next to other firewalls on the same host.
//
// Why is this needed at all? nftables lets every program keep its own table,
// and VeloOS's rules live only in "ip veloos". But a packet passes through
// EVERY table hooked into the same place, and a "drop" anywhere is final, while
// an "accept" only ends that one table. So if another program drops forwarded
// traffic, our own "accept" cannot override it. Common cases:
//
//	Docker     sets the iptables FORWARD policy to DROP
//	ufw        sets the iptables FORWARD policy to DROP (DEFAULT_FORWARD_POLICY)
//	firewalld  rejects forwarded traffic from interfaces outside its zones
//
// The only correct fix is to ask each of them to let VeloOS's bridges through,
// using their own tools, exactly as Docker and the CNI "firewall" plugin do:
//
//	iptables   two ACCEPT rules at the top of FORWARD for velo* bridges
//	firewalld  the bridges are put in the "trusted" zone (runtime only)
//
// This does not weaken isolation: VeloOS's own drop rules run earlier
// (priority -10) and a drop is final. These steps only run when such a
// firewall is detected. A restart or reload of those services removes them, so
// they are checked again soon after another program changes its nftables
// tables or chains (see watchForeignFirewalls), and at least once a minute.
package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// watchForeignFirewalls calls changed whenever another program creates,
// removes or updates an nftables table or chain, including a chain's policy.
// That is what a firewalld reload or restart, "ufw enable" or a Docker start
// does, and exactly when they may have undone the compatibility steps.
// Changes to VeloOS's own table and to single rules are ignored, so routine
// rule updates by other programs cost nothing. If the subscription fails,
// only the periodic check remains.
func watchForeignFirewalls(changed func()) error {
	conn, err := netlink.Dial(unix.NETLINK_NETFILTER, nil)
	if err != nil {
		return err
	}
	if err := conn.JoinGroup(unix.NFNLGRP_NFTABLES); err != nil {
		conn.Close()
		return err
	}
	go func() {
		defer conn.Close()
		for {
			messages, err := conn.Receive()
			if errors.Is(err, unix.ENOBUFS) {
				changed() // events were dropped; assume one of them mattered
				continue
			}
			if err != nil {
				return
			}
			for _, message := range messages {
				if foreignFirewallChange(message) {
					changed()
					break
				}
			}
		}
	}()
	return nil
}

// foreignFirewallChange reports whether an nftables notification is a table or
// chain change in a table that is not VeloOS's.
func foreignFirewallChange(message netlink.Message) bool {
	if message.Header.Type>>8 != unix.NFNL_SUBSYS_NFTABLES {
		return false
	}
	switch message.Header.Type & 0xff {
	case unix.NFT_MSG_NEWTABLE, unix.NFT_MSG_DELTABLE, unix.NFT_MSG_NEWCHAIN, unix.NFT_MSG_DELCHAIN:
	default:
		return false
	}
	if len(message.Data) < 4 {
		return true
	}
	// The data starts with a 4-byte nfgenmsg header. NFTA_TABLE_NAME and
	// NFTA_CHAIN_TABLE are both attribute 1.
	decoder, err := netlink.NewAttributeDecoder(message.Data[4:])
	if err != nil {
		return true
	}
	for decoder.Next() {
		if decoder.Type() == unix.NFTA_TABLE_NAME {
			return decoder.String() != firewallTable
		}
	}
	return true
}

// iptablesCompatComment marks VeloOS's rules in iptables listings.
const iptablesCompatComment = "VeloOS: allow container networks"

// iptablesCompatRules are each inserted at the top of FORWARD, ahead of the
// rules (and DROP policy) of Docker or ufw. Their order does not matter: both
// accept.
var iptablesCompatRules = [][]string{
	// Replies and traffic to published ports may enter a bridge.
	{"-o", bridgePrefix + "+", "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED,DNAT", "-m", "comment", "--comment", iptablesCompatComment, "-j", "ACCEPT"},
	// Containers may send traffic out (isolation already ran before this).
	{"-i", bridgePrefix + "+", "-m", "comment", "--comment", iptablesCompatComment, "-j", "ACCEPT"},
}

// firewallCompat knows how to talk to the other firewalls.
type firewallCompat struct {
	run      commandRunner
	lookPath func(string) (string, error)
	root     string // "/" on a real host; tests use a temporary folder
}

func newFirewallCompat() *firewallCompat {
	return &firewallCompat{run: runCommand, lookPath: exec.LookPath, root: "/"}
}

// iptablesForwardDrops reports whether some iptables FORWARD chain drops
// traffic by default. With the iptables-nft backend we can read the policy
// directly from nftables; with the old "legacy" backend we only know the
// filter table is in use, so we assume the worst.
func iptablesForwardDrops(conn *nftables.Conn, root string) bool {
	if chains, err := conn.ListChainsOfTableFamily(nftables.TableFamilyIPv4); err == nil {
		for _, chain := range chains {
			if chain.Table.Name == "filter" && chain.Name == "FORWARD" && chain.Policy != nil && *chain.Policy == nftables.ChainPolicyDrop {
				return true
			}
		}
	}
	if data, err := os.ReadFile(root + "/proc/net/ip_tables_names"); err == nil {
		for _, name := range strings.Fields(string(data)) {
			if name == "filter" {
				return true
			}
		}
	}
	return false
}

// ensureIptables adds the ACCEPT rules to every iptables variant that is
// installed and in use. "-C" checks whether a rule exists, so repeated calls
// change nothing.
func (f *firewallCompat) ensureIptables(ctx context.Context) error {
	var lastErr error
	for _, program := range []string{"iptables", "iptables-legacy"} {
		if _, err := f.lookPath(program); err != nil {
			continue
		}
		// iptables-legacy only matters if the legacy tables are loaded.
		if program == "iptables-legacy" {
			if _, err := os.Stat(f.root + "/proc/net/ip_tables_names"); err != nil {
				continue
			}
		}
		for _, rule := range iptablesCompatRules {
			if _, err := f.run(ctx, "", program, append([]string{"-w", "-C", "FORWARD"}, rule...)...); err == nil {
				continue
			}
			if _, err := f.run(ctx, "", program, append([]string{"-w", "-I", "FORWARD", "1"}, rule...)...); err != nil {
				lastErr = err
			}
		}
	}
	return lastErr
}

// firewalldRunning reports whether firewalld is active.
func (f *firewallCompat) firewalldRunning(ctx context.Context) bool {
	if _, err := os.Stat(f.root + "/run/firewalld"); err != nil {
		return false
	}
	if _, err := f.lookPath("firewall-cmd"); err != nil {
		return false
	}
	output, err := f.run(ctx, "", "firewall-cmd", "--state")
	return err == nil && strings.TrimSpace(string(output)) == "running"
}

// ensureFirewalld puts every VeloOS bridge in firewalld's trusted zone.
func (f *firewallCompat) ensureFirewalld(ctx context.Context, bridges []string) error {
	var lastErr error
	for _, bridge := range bridges {
		if _, err := f.run(ctx, "", "firewall-cmd", "--zone=trusted", "--query-interface="+bridge); err == nil {
			continue
		}
		// --change-interface also moves a bridge out of another zone.
		if _, err := f.run(ctx, "", "firewall-cmd", "--zone=trusted", "--change-interface="+bridge); err != nil {
			lastErr = err
		}
	}
	return lastErr
}
