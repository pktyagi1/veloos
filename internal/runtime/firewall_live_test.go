// Root-only test: loads the real firewall rules into the kernel, inside a
// throwaway network namespace so the host's own firewall is never touched.
// It proves the kernel accepts every expression VeloOS builds, which the
// pure unit tests in networks_test.go cannot.
//
//	sudo env VELOOS_TEST_FIREWALL=1 go test -count=1 ./internal/runtime -run '^TestLiveFirewall'
package runtime

import (
	"crypto/rand"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/google/nftables"
	"github.com/vishvananda/netns"
)

// testNamespace creates a named network namespace (so the nft tool can look
// inside with "ip netns exec") and removes it when the test ends.
func testNamespace(t *testing.T) (netns.NsHandle, string) {
	t.Helper()
	if os.Getenv("VELOOS_TEST_FIREWALL") == "" || os.Geteuid() != 0 {
		t.Skip("run as root with VELOOS_TEST_FIREWALL=1 to load rules into the kernel")
	}
	// netns.NewNamed switches the calling thread into the new namespace, so
	// pin the goroutine to its thread and switch back right away.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	original, err := netns.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	name := "velotest-" + strings.ToLower(rand.Text()[:8])
	handle, err := netns.NewNamed(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := netns.Set(original); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		handle.Close()
		_ = netns.DeleteNamed(name)
	})
	return handle, name
}

func TestLiveFirewallRules(t *testing.T) {
	handle, name := testNamespace(t)
	conn, err := nftables.New(nftables.WithNetNSFd(int(handle)))
	if err != nil {
		t.Fatal(err)
	}

	plan := IsolationPlan{
		NATNetworks:  []NATNetwork{{Name: DefaultNetwork, Bridge: "velo0", Subnet: "10.42.0.0/24"}, {Name: "web", Bridge: "velo1", Subnet: "10.42.1.0/24"}},
		LANAddresses: []string{"192.168.1.200-192.168.1.220", "192.168.1.50"},
		Published: []PublishedPort{
			{Container: "api", IP: "10.42.1.5", PortMapping: PortMapping{HostIP: "127.0.0.1", HostPort: 9000, ContainerPort: 80, Protocol: "tcp"}},
			{Container: "dns", IP: "10.42.0.7", PortMapping: PortMapping{HostPort: 53, ContainerPort: 5353, Protocol: "udp"}},
		},
	}
	rules, err := hostRules(plan)
	if err != nil {
		t.Fatal(err)
	}
	if tableIntact(conn, hostChains(), rules) {
		t.Fatal("table reported intact before it was created")
	}
	// Twice: the second run replaces the first in one transaction.
	for range 2 {
		if err := replaceTable(conn, hostChains(), rules); err != nil {
			t.Fatal(err)
		}
	}
	if !tableIntact(conn, hostChains(), rules) {
		t.Fatal("freshly installed table not intact")
	}

	// Ask the nft tool how the kernel understood the rules.
	output, err := exec.Command("ip", "netns", "exec", name, "nft", "list", "table", "ip", firewallTable).CombinedOutput()
	if err != nil {
		t.Fatalf("nft list: %v\n%s", err, output)
	}
	listing := string(output)
	t.Logf("kernel listing:\n%s", listing)
	for _, want := range []string{
		"hook forward priority filter - 10",
		"ct status dnat accept",
		`iifname "velo0" oifname "velo*" oifname != "velo0" drop`,
		"ip daddr 192.168.1.200-192.168.1.220 drop",
		"ip saddr 10.42.0.0/24 ip daddr != 10.42.0.0/24 masquerade",
		"ip saddr 127.0.0.0/8 masquerade",
		"fib daddr type local jump published",
		"ip daddr 127.0.0.1 tcp dport 9000 dnat to 10.42.1.5:80",
		"udp dport 53 dnat to 10.42.0.7:5353",
		`comment "container api: 127.0.0.1:9000/tcp -> 10.42.1.5:80"`,
	} {
		if !strings.Contains(listing, want) {
			t.Errorf("listing lacks %q", want)
		}
	}

	// Somebody deletes a rule: the table is no longer intact.
	if out, err := exec.Command("ip", "netns", "exec", name, "nft", "flush", "chain", "ip", firewallTable, chainPublished).CombinedOutput(); err != nil {
		t.Fatalf("flush: %v %s", err, out)
	}
	if tableIntact(conn, hostChains(), rules) {
		t.Fatal("flushed chain not detected")
	}
	if err := deleteTable(conn, nftables.TableFamilyIPv4, firewallTable); err != nil || tableIntact(conn, hostChains(), rules) {
		t.Fatalf("delete: %v", err)
	}
}

func TestLiveFirewallContainerRules(t *testing.T) {
	handle, name := testNamespace(t)
	conn, err := nftables.New(nftables.WithNetNSFd(int(handle)))
	if err != nil {
		t.Fatal(err)
	}
	rules, err := containerRules([]string{"10.42.0.0/24", "192.168.50.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	if err := replaceTable(conn, containerChains(), rules); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command("ip", "netns", "exec", name, "nft", "list", "table", "ip", firewallTable).CombinedOutput()
	if err != nil {
		t.Fatalf("nft list: %v\n%s", err, output)
	}
	listing := string(output)
	for _, want := range []string{"hook input priority filter - 10", "hook output priority filter - 10", "ip saddr 192.168.50.0/24 drop", "ip daddr 10.42.0.0/24 drop"} {
		if !strings.Contains(listing, want) {
			t.Errorf("listing lacks %q:\n%s", want, listing)
		}
	}
}
