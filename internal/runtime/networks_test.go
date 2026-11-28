// Tests for network definitions (networks.go), firewall rules (firewall.go),
// the IP allocator (ipam.go), firewall coexistence (netcompat.go),
// network-change rules (network_manager.go) and `velod check` (hostcheck.go).
// None of them need root: host commands go through a fake runner.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

func natSpec(name, subnet string) NetworkSpec {
	return NetworkSpec{Name: name, Driver: DriverNAT, Subnet: subnet}
}

func lanSpec() NetworkSpec {
	return NetworkSpec{Name: "office", Driver: DriverIPvlan, Subnet: "192.168.1.0/24", Gateway: "192.168.1.1",
		RangeStart: "192.168.1.200", RangeEnd: "192.168.1.220", Parent: "eth0", VLAN: 20}
}

func TestNetworkSpecDefaults(t *testing.T) {
	// A NAT network needs only a name and subnet; the rest is filled in.
	spec, err := natSpec("backend", "10.88.1.7/24").normalize()
	if err != nil {
		t.Fatal(err)
	}
	if spec.Subnet != "10.88.1.0/24" || spec.Gateway != "10.88.1.1" || spec.RangeStart != "10.88.1.2" || spec.RangeEnd != "10.88.1.127" {
		t.Fatalf("defaults=%+v", spec)
	}
	// A /28 has 14 usable addresses: .1 gateway, pool .2-.7, static .8-.14.
	small, err := natSpec("small", "10.88.2.0/28").normalize()
	if err != nil || small.RangeStart != "10.88.2.2" || small.RangeEnd != "10.88.2.7" {
		t.Fatalf("small=%+v err=%v", small, err)
	}
	lan, err := lanSpec().normalize()
	if err != nil || lan.Master() != "eth0.20" || !lan.LAN() {
		t.Fatalf("lan=%+v err=%v", lan, err)
	}
}

func TestNetworkSpecValidation(t *testing.T) {
	cases := map[string]NetworkSpec{
		"reserved name":        natSpec("none", "10.88.1.0/24"),
		"uppercase name":       natSpec("Backend", "10.88.1.0/24"),
		"unknown driver":       {Name: "x", Driver: "overlay", Subnet: "10.88.1.0/24"},
		"IPv6 subnet":          natSpec("x", "fd00::/64"),
		"NAT subnet too large": natSpec("x", "10.0.0.0/8"),
		"subnet too small":     natSpec("x", "10.88.1.0/30"),
		"gateway outside":      {Name: "x", Driver: DriverNAT, Subnet: "10.88.1.0/24", Gateway: "10.88.2.1"},
		"gateway is broadcast": {Name: "x", Driver: DriverNAT, Subnet: "10.88.1.0/24", Gateway: "10.88.1.255"},
		"half a pool":          {Name: "x", Driver: DriverNAT, Subnet: "10.88.1.0/24", RangeStart: "10.88.1.10"},
		"reversed pool":        {Name: "x", Driver: DriverNAT, Subnet: "10.88.1.0/24", RangeStart: "10.88.1.50", RangeEnd: "10.88.1.10"},
		"NAT with parent":      {Name: "x", Driver: DriverNAT, Subnet: "10.88.1.0/24", Parent: "eth0"},
	}
	lanCases := map[string]func(*NetworkSpec){
		"LAN without gateway": func(s *NetworkSpec) { s.Gateway = "" },
		"LAN without pool":    func(s *NetworkSpec) { s.RangeStart, s.RangeEnd = "", "" },
		"LAN without parent":  func(s *NetworkSpec) { s.Parent = "" },
		"LAN bad parent":      func(s *NetworkSpec) { s.Parent = "eth0; rm -rf /" },
		"LAN VLAN too high":   func(s *NetworkSpec) { s.VLAN = 4095 },
	}
	for name, change := range lanCases {
		spec := lanSpec()
		change(&spec)
		cases[name] = spec
	}
	for name, spec := range cases {
		if err := ValidateNetwork(spec); err == nil {
			t.Errorf("%s: accepted %+v", name, spec)
		}
	}
}

func TestStaticIPRules(t *testing.T) {
	spec, err := natSpec("backend", "10.88.1.0/24").normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkStaticIP(spec, "10.88.1.200"); err != nil {
		t.Fatalf("valid static IP rejected: %v", err)
	}
	for _, bad := range []string{"10.88.1.50", "10.88.1.1", "10.88.1.0", "10.88.1.255", "10.88.2.5", "nope"} {
		if err := checkStaticIP(spec, bad); err == nil {
			t.Errorf("static IP %s accepted", bad)
		}
	}
	// Containers may also send their static IP in an unusual spelling.
	if !sameIP("10.88.1.200", "10.88.1.200") || sameIP("10.88.1.200", "10.88.1.201") || sameIP("", "") {
		t.Fatal("sameIP")
	}
}

func TestAttachConfig(t *testing.T) {
	nat, _ := natSpec("backend", "10.88.1.0/24").normalize()
	network := &nativeNetwork{}
	data, err := network.Config(nat, "10.88.1.200")
	if err != nil {
		t.Fatal(err)
	}
	config, legacy, err := parseAttachConfig(data)
	if err != nil || legacy || config.Network.Name != "backend" || config.StaticIP != "10.88.1.200" {
		t.Fatalf("config=%+v legacy=%v err=%v", config, legacy, err)
	}
	// Containers started by older versions stored a CNI configuration; only
	// the network name can be recovered from it.
	for stored, want := range map[string]string{`{"name":"veloos","plugins":[]}`: DefaultNetwork, `{"name":"veloos-lab"}`: "lab"} {
		config, legacy, err := parseAttachConfig([]byte(stored))
		if err != nil || !legacy || config.Network.Name != want {
			t.Errorf("%s: config=%+v legacy=%v err=%v", stored, config, legacy, err)
		}
	}
	if _, _, err := parseAttachConfig([]byte(`{"name":"other"}`)); err == nil {
		t.Fatal("foreign configuration accepted")
	}
}

func TestIPAllocator(t *testing.T) {
	spec := NetworkSpec{Name: "small", Subnet: "10.9.0.0/29", Gateway: "10.9.0.1", RangeStart: "10.9.0.1", RangeEnd: "10.9.0.4"}
	path := filepath.Join(t.TempDir(), "ipam.json")
	allocator, err := newIPAllocator(path)
	if err != nil {
		t.Fatal(err)
	}
	allocate := func(id, static string) string {
		t.Helper()
		ip, err := allocator.Allocate(spec, id, static)
		if err != nil {
			t.Fatalf("allocate %s: %v", id, err)
		}
		return ip.String()
	}
	// The gateway is skipped; asking twice returns the same address.
	if a := allocate("a", ""); a != "10.9.0.2" || allocate("a", "") != a {
		t.Fatalf("a=%s", a)
	}
	if b := allocate("b", ""); b != "10.9.0.3" {
		t.Fatalf("b=%s", b)
	}
	if _, err := allocator.Allocate(spec, "c", "10.9.0.3"); err == nil || !strings.Contains(err.Error(), "used by container b") {
		t.Fatalf("static conflict: %v", err)
	}
	if c := allocate("c", ""); c != "10.9.0.4" {
		t.Fatalf("c=%s", c)
	}
	if _, err := allocator.Allocate(spec, "d", ""); err == nil || !strings.Contains(err.Error(), "full") {
		t.Fatalf("full pool: %v", err)
	}
	// Addresses are handed out round robin: after the end of the pool the
	// search wraps around and finds the released address.
	if err := allocator.Release("small", "a"); err != nil {
		t.Fatal(err)
	}
	if d := allocate("d", ""); d != "10.9.0.2" {
		t.Fatalf("d=%s", d)
	}
	// Records survive a restart; Reserve detects double use.
	reloaded, err := newIPAllocator(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := reloaded.Reserve("small", "d", "10.9.0.2"); err != nil {
		t.Fatalf("own address: %v", err)
	}
	if err := reloaded.Reserve("small", "x", "10.9.0.2"); err == nil {
		t.Fatal("double use not reported")
	}
	if err := reloaded.ForgetNetwork("small"); err != nil || len(reloaded.data.Networks) != 0 {
		t.Fatalf("forget: %v %v", err, reloaded.data.Networks)
	}
}

func TestInterfaceNaming(t *testing.T) {
	if got := vlanLinkName("eth0", 20); got != "eth0.20" {
		t.Fatalf("vlan=%s", got)
	}
	if got := vlanLinkName("enx00e04c680abc", 4094); len(got) > maxInterfaceName || !strings.HasSuffix(got, ".4094") {
		t.Fatalf("long vlan=%s", got)
	}
	if got := nextBridge([]NetworkSpec{{Bridge: "velo0"}, {Bridge: "velo2"}, {}}); got != "velo1" {
		t.Fatalf("bridge=%s", got)
	}
}

func TestNetworksFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "networks.json")
	// First start: the default network is created from the given subnet.
	specs, err := loadNetworks(path, "10.50.0.0/24")
	if err != nil || len(specs) != 1 || specs[0].Bridge != "velo0" || specs[0].Subnet != "10.50.0.0/24" {
		t.Fatalf("seed=%+v err=%v", specs, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("file mode: %v %v", info, err)
	}
	backend, _ := natSpec("backend", "10.88.1.0/24").normalize()
	backend.Bridge = "velo1"
	if err := saveNetworks(path, append(specs, backend)); err != nil {
		t.Fatal(err)
	}
	// Later starts read the file; the subnet flag no longer matters.
	again, err := loadNetworks(path, "10.99.0.0/24")
	if err != nil || len(again) != 2 || again[0].Name != "backend" || again[0].Bridge != "velo1" || again[1].Subnet != "10.50.0.0/24" {
		t.Fatalf("reload=%+v err=%v", again, err)
	}
	if err := os.WriteFile(path, []byte(`{"networks":[{"name":"BAD"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadNetworks(path, ""); err == nil {
		t.Fatal("invalid file accepted")
	}
	if err := os.WriteFile(path, []byte(`{"version":2,"networks":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadNetworks(path, ""); err == nil || !strings.Contains(err.Error(), "unsupported networks version 2") {
		t.Fatalf("future networks version was not rejected: %v", err)
	}
	legacy, err := json.Marshal(struct {
		Networks []NetworkSpec `json:"networks"`
	}{Networks: []NetworkSpec{backend}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := loadNetworks(path, ""); err != nil || len(got) != 1 || got[0].Bridge != "velo1" {
		t.Fatalf("legacy versionless file=%+v err=%v", got, err)
	}
	if _, err := initialNetworks("", ""); err != nil {
		t.Fatal(err)
	}
}

func TestNetworkConflicts(t *testing.T) {
	defaultNetwork, _ := natSpec(DefaultNetwork, DefaultSubnet).normalize()
	lan, _ := lanSpec().normalize()
	others := []NetworkSpec{defaultNetwork, lan}

	backend, _ := natSpec("backend", "10.88.1.0/24").normalize()
	if err := checkAgainstOthers(backend, others, []string{"192.168.1.0/24"}); err != nil {
		t.Fatalf("valid network rejected: %v", err)
	}
	overlapping, _ := natSpec("other", "10.42.0.0/16").normalize()
	if err := checkAgainstOthers(overlapping, others, nil); err == nil {
		t.Fatal("overlap with the default network accepted")
	}
	home, _ := natSpec("home", "192.168.1.0/24").normalize()
	if err := checkAgainstOthers(home, []NetworkSpec{defaultNetwork}, []string{"192.168.1.0/24"}); err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("overlap with the host accepted: %v", err)
	}
	// A LAN network is SUPPOSED to share the host's subnet.
	if err := checkAgainstOthers(lan, []NetworkSpec{defaultNetwork}, []string{"192.168.1.0/24"}); err != nil {
		t.Fatalf("LAN network rejected: %v", err)
	}
	mixed := lanSpec()
	mixed.Name, mixed.Driver, mixed.Subnet, mixed.Gateway, mixed.RangeStart, mixed.RangeEnd = "lab", DriverMacvlan, "192.168.5.0/24", "192.168.5.1", "192.168.5.10", "192.168.5.20"
	mixed, _ = mixed.normalize()
	if err := checkAgainstOthers(mixed, others, nil); err == nil {
		t.Fatal("macvlan and ipvlan on one interface accepted")
	}
	if !masterInUse(mixed, others) || masterInUse(backend, others) {
		t.Fatal("masterInUse")
	}

	// Settings of existing containers must still fit after an edit.
	if err := checkSettingsFit(lan, Settings{Ports: []PortMapping{{HostPort: 80, ContainerPort: 80}}}); err == nil {
		t.Fatal("ports on a LAN network accepted")
	}
	if err := checkSettingsFit(backend, Settings{StaticIP: "10.88.1.10"}); err == nil {
		t.Fatal("static IP inside the pool accepted")
	}
	if got := natNetworks([]NetworkSpec{{Name: "b", Bridge: "velo1", Driver: DriverNAT}, lan, {Name: "a", Bridge: "velo0", Driver: DriverNAT}}); len(got) != 2 || got[0].Bridge != "velo0" || got[1].Bridge != "velo1" {
		t.Fatalf("NAT networks=%v", got)
	}
}

// fakeRunner records commands and can fail some of them.
type fakeRunner struct {
	commands []string
	fail     func(command string) bool
	output   map[string]string
}

func (f *fakeRunner) run(_ context.Context, stdin, name string, arguments ...string) ([]byte, error) {
	command := strings.TrimSpace(name + " " + strings.Join(arguments, " "))
	f.commands = append(f.commands, command)
	if f.fail != nil && f.fail(command) {
		return nil, errors.New("failed")
	}
	return []byte(f.output[command]), nil
}

// ruleComments returns a function that groups rule comments by chain. It is
// curried so that ruleComments(t)(hostRules(plan)) works.
func ruleComments(t *testing.T) func([]plannedRule, error) map[string][]string {
	return func(rules []plannedRule, err error) map[string][]string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		byChain := map[string][]string{}
		for _, rule := range rules {
			if len(rule.exprs) == 0 {
				t.Fatalf("rule %q has no expressions", rule.comment)
			}
			byChain[rule.chain] = append(byChain[rule.chain], rule.comment)
		}
		return byChain
	}
}

func TestHostRules(t *testing.T) {
	// No networks: an empty table.
	if rules, err := hostRules(IsolationPlan{}); err != nil || len(rules) != 0 {
		t.Fatalf("empty plan: %v %v", rules, err)
	}

	plan := IsolationPlan{
		NATNetworks:  []NATNetwork{{Name: "web", Bridge: "velo1", Subnet: "10.88.1.0/24"}, {Name: DefaultNetwork, Bridge: "velo0", Subnet: "10.88.0.0/24"}},
		LANAddresses: []string{"192.168.1.200-192.168.1.220", "192.168.1.50"},
		Published: []PublishedPort{
			{Container: "api", IP: "10.88.1.5", PortMapping: PortMapping{HostIP: "127.0.0.1", HostPort: 9000, ContainerPort: 80, Protocol: "tcp"}},
			{Container: "dns", IP: "10.88.0.7", PortMapping: PortMapping{HostPort: 53, ContainerPort: 53, Protocol: "udp"}},
		},
	}
	chains := ruleComments(t)(hostRules(plan))
	want := map[string][]string{
		chainForward: {
			"published ports may be used from any network",
			"network default: no traffic to other VeloOS networks",
			"network web: no traffic to other VeloOS networks",
			"NAT networks may not reach LAN network address 192.168.1.200-192.168.1.220",
			"NAT networks may not reach LAN network address 192.168.1.50",
		},
		chainPostrouting: {
			"network default: internet access through the host's address",
			"network default: a container may use a published port of its own network",
			"network default: the host may use published ports via 127.0.0.1",
			"network web: internet access through the host's address",
			"network web: a container may use a published port of its own network",
			"network web: the host may use published ports via 127.0.0.1",
		},
		chainPrerouting: {"traffic for this host goes through the published ports"},
		chainOutput:     {"traffic for this host goes through the published ports"},
		chainPublished: {
			"container dns: *:53/udp -> 10.88.0.7:53",
			"container api: 127.0.0.1:9000/tcp -> 10.88.1.5:80",
		},
	}
	for chain, comments := range want {
		if !slices.Equal(chains[chain], comments) {
			t.Errorf("chain %s:\n got  %q\n want %q", chain, chains[chain], comments)
		}
	}
	// The order of the plan does not matter: the same rules come out, so a
	// repeated sync with an unchanged plan changes nothing.
	reversed := plan
	reversed.NATNetworks = []NATNetwork{plan.NATNetworks[1], plan.NATNetworks[0]}
	reversed.Published = []PublishedPort{plan.Published[1], plan.Published[0]}
	if again := ruleComments(t)(hostRules(reversed)); !reflect.DeepEqual(again, chains) {
		t.Fatalf("order-dependent rules: %v", again)
	}

	// One NAT network: nothing to isolate from, but still NAT.
	single := ruleComments(t)(hostRules(IsolationPlan{NATNetworks: plan.NATNetworks[:1]}))
	if len(single[chainForward]) != 1 || len(single[chainPostrouting]) != 3 || len(single[chainPublished]) != 0 {
		t.Fatalf("single=%v", single)
	}

	// Bad input is reported, not half applied.
	for _, bad := range []IsolationPlan{
		{NATNetworks: []NATNetwork{{Name: "x", Bridge: "velo0", Subnet: "nonsense"}}},
		{NATNetworks: plan.NATNetworks, LANAddresses: []string{"192.168.1.9-192.168.1.1"}},
		{Published: []PublishedPort{{Container: "c", IP: "bad", PortMapping: PortMapping{HostPort: 1, ContainerPort: 1, Protocol: "tcp"}}}},
	} {
		if _, err := hostRules(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestAddressRange(t *testing.T) {
	for text, want := range map[string]string{
		"192.168.1.50":                "192.168.1.50-192.168.1.50",
		"192.168.1.200-192.168.1.220": "192.168.1.200-192.168.1.220",
	} {
		first, last, err := parseAddressRange(text)
		if err != nil || first.String()+"-"+last.String() != want {
			t.Errorf("%s: %v-%v %v", text, first, last, err)
		}
	}
	for _, bad := range []string{"", "x", "10.0.0.5-10.0.0.1", "10.0.0.1-y", "::1"} {
		if _, _, err := parseAddressRange(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestLANIsolationPlan(t *testing.T) {
	specs := []NetworkSpec{
		{Name: "default", Driver: DriverNAT, Subnet: "10.42.0.0/24", Bridge: "velo0"},
		{Name: "office", Driver: DriverMacvlan, Subnet: "192.168.1.0/24", RangeStart: "192.168.1.200", RangeEnd: "192.168.1.220", Parent: "eth0"},
		// Same NIC and VLAN as office: only the firewall can keep them apart.
		{Name: "lab", Driver: DriverMacvlan, Subnet: "192.168.50.0/24", RangeStart: "192.168.50.10", RangeEnd: "192.168.50.20", Parent: "eth0"},
	}
	users := map[string][]networkUser{
		"default": {{id: "web", ip: "10.42.0.5", attached: true, settings: Settings{Ports: []PortMapping{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}}}}},
		"office":  {{id: "nas", ip: "192.168.1.50", attached: true, settings: Settings{StaticIP: "192.168.1.50", Ports: []PortMapping{{HostPort: 9, ContainerPort: 9, Protocol: "tcp"}}}}, {id: "auto"}},
		"lab":     {{id: "db", settings: Settings{StaticIP: "192.168.50.5"}}, {id: "copy", settings: Settings{StaticIP: "192.168.50.5"}}},
	}
	plan := isolationPlan(specs, users)
	want := []string{"192.168.1.200-192.168.1.220", "192.168.1.50", "192.168.50.10-192.168.50.20", "192.168.50.5"}
	if len(plan.NATNetworks) != 1 || plan.NATNetworks[0] != (NATNetwork{Name: "default", Bridge: "velo0", Subnet: "10.42.0.0/24"}) || !slices.Equal(plan.LANAddresses, want) {
		t.Fatalf("plan=%+v", plan)
	}
	// Only NAT containers get published-port rules; LAN containers own their address.
	if len(plan.Published) != 1 || plan.Published[0].Container != "web" || plan.Published[0].IP != "10.42.0.5" {
		t.Fatalf("published=%+v", plan.Published)
	}
	if got := blockedSubnets(specs, "office"); !slices.Equal(got, []string{"10.42.0.0/24", "192.168.50.0/24"}) {
		t.Fatalf("office blocks %v", got)
	}
	if got := blockedSubnets(specs, "lab"); !slices.Equal(got, []string{"10.42.0.0/24", "192.168.1.0/24"}) {
		t.Fatalf("lab blocks %v", got)
	}
}

func TestContainerRules(t *testing.T) {
	chains := ruleComments(t)(containerRules([]string{"10.42.0.0/24", "192.168.50.0/24"}))
	want := []string{"other VeloOS network 10.42.0.0/24", "other VeloOS network 192.168.50.0/24"}
	if !slices.Equal(chains[chainIncoming], want) || !slices.Equal(chains[chainOutgoing], want) {
		t.Fatalf("chains=%v", chains)
	}
	if rules, err := containerRules(nil); err != nil || len(rules) != 0 {
		t.Fatalf("no other networks: %v %v", rules, err)
	}
	if _, err := containerRules([]string{"bad"}); err == nil {
		t.Fatal("bad subnet accepted")
	}
}

func TestInterfaceNamesFit(t *testing.T) {
	host, temporary := interfaceNames(strings.Repeat("very-long-container-name", 4))
	if len(host) > maxInterfaceName || len(temporary) > maxInterfaceName || host == temporary || !strings.HasPrefix(host, "veth") {
		t.Fatalf("host=%s temporary=%s", host, temporary)
	}
	if other, _ := interfaceNames("another"); other == host {
		t.Fatal("different containers share an interface name")
	}
}

func TestFirewallCompat(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "run/firewalld"), 0o755); err != nil {
		t.Fatal(err)
	}
	found := func(string) (string, error) { return "/usr/sbin/x", nil }

	// iptables: the first rule exists already, the second is inserted.
	// iptables-legacy is skipped because its tables are not loaded.
	runner := &fakeRunner{fail: func(command string) bool {
		return strings.Contains(command, "-C FORWARD") && strings.Contains(command, "-i velo+")
	}}
	compat := &firewallCompat{run: runner.run, lookPath: found, root: root}
	if err := compat.ensureIptables(context.Background()); err != nil {
		t.Fatal(err)
	}
	var inserted []string
	for _, command := range runner.commands {
		if strings.Contains(command, "-I FORWARD 1") {
			inserted = append(inserted, command)
		}
		if strings.HasPrefix(command, "iptables-legacy") {
			t.Errorf("legacy touched: %s", command)
		}
	}
	if len(inserted) != 1 || !strings.HasPrefix(inserted[0], "iptables -w -I FORWARD 1 -i velo+") {
		t.Fatalf("inserted=%q", inserted)
	}

	// firewalld: running, velo0 is trusted already, velo1 is moved there.
	runner = &fakeRunner{
		output: map[string]string{"firewall-cmd --state": "running\n"},
		fail:   func(command string) bool { return command == "firewall-cmd --zone=trusted --query-interface=velo1" },
	}
	compat = &firewallCompat{run: runner.run, lookPath: found, root: root}
	if !compat.firewalldRunning(context.Background()) {
		t.Fatal("firewalld not detected")
	}
	if err := compat.ensureFirewalld(context.Background(), []string{"velo0", "velo1"}); err != nil {
		t.Fatal(err)
	}
	if last := runner.commands[len(runner.commands)-1]; last != "firewall-cmd --zone=trusted --change-interface=velo1" || slices.Contains(runner.commands, "firewall-cmd --zone=trusted --change-interface=velo0") {
		t.Fatalf("commands=%q", runner.commands)
	}
	compat.root = t.TempDir() // no /run/firewalld
	if compat.firewalldRunning(context.Background()) {
		t.Fatal("firewalld detected without its run folder")
	}
}

func TestForeignFirewallChange(t *testing.T) {
	message := func(kind uint16, family byte, table string) netlink.Message {
		encoder := netlink.NewAttributeEncoder()
		encoder.String(unix.NFTA_TABLE_NAME, table)
		attributes, err := encoder.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return netlink.Message{
			Header: netlink.Header{Type: netlink.HeaderType(unix.NFNL_SUBSYS_NFTABLES<<8 | kind)},
			Data:   append([]byte{family, 0, 0, 0}, attributes...),
		}
	}
	for _, test := range []struct {
		name    string
		message netlink.Message
		want    bool
	}{
		{"firewalld reload recreates its table", message(unix.NFT_MSG_NEWTABLE, unix.NFPROTO_INET, "firewalld"), true},
		{"ufw sets the FORWARD policy", message(unix.NFT_MSG_NEWCHAIN, unix.NFPROTO_IPV4, "filter"), true},
		{"VeloOS replaces its own table", message(unix.NFT_MSG_NEWCHAIN, unix.NFPROTO_IPV4, firewallTable), false},
		{"another program adds a rule", message(unix.NFT_MSG_NEWRULE, unix.NFPROTO_IPV4, "filter"), false},
	} {
		if got := foreignFirewallChange(test.message); got != test.want {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
}

func TestCompatDueAfterForeignChange(t *testing.T) {
	network := &nativeNetwork{}
	start := time.Now()
	if !network.compatDueLocked(start) {
		t.Fatal("first check is not due")
	}
	network.foreignChange.Store(true)
	if network.compatDueLocked(start.Add(compatMinInterval / 2)) {
		t.Fatal("a foreign change triggered a check before compatMinInterval")
	}
	if !network.compatDueLocked(start.Add(compatMinInterval)) {
		t.Fatal("a foreign change did not trigger a check after compatMinInterval")
	}
	if network.compatDueLocked(start.Add(2 * compatMinInterval)) {
		t.Fatal("check repeated without a new change")
	}
	if !network.compatDueLocked(start.Add(compatMinInterval + compatInterval)) {
		t.Fatal("periodic check is not due after compatInterval")
	}
}

func TestHostCheck(t *testing.T) {
	// Build a pretend host in a temporary folder.
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sys/fs/cgroup/cgroup.controllers", "cpu memory pids")
	write("sys/fs/selinux/enforce", "1")
	write("sys/module/nf_tables/refcnt", "1")
	write("etc/ufw/ufw.conf", "ENABLED=yes\n")
	write("run/docker.sock", "")
	write("run/firewalld/.keep", "")
	write("proc/sys/net/ipv4/ip_forward", "0\n")
	// iptables is installed, firewall-cmd is not.
	lookPath := func(name string) (string, error) {
		if name == "iptables" {
			return "/usr/sbin/iptables", nil
		}
		return "", errors.New("not found")
	}

	results := CheckHost(HostCheckConfig{Root: root, ContainerdSocket: "/run/containerd/containerd.sock", lookPath: lookPath})
	status := map[string]string{}
	for _, result := range results {
		status[result.Name] = result.Status
	}
	want := map[string]string{
		"containerd":      CheckFail, // no socket in the pretend host
		"nftables":        CheckOK,
		"docker":          CheckOK, // iptables is there to open FORWARD
		"ufw":             CheckOK,
		"firewalld":       CheckFail, // firewall-cmd missing
		"published ports": CheckWarn,
		"ip forwarding":   CheckWarn,
		"cgroups":         CheckOK,
		"selinux":         CheckWarn,
	}
	for name, expected := range want {
		if status[name] != expected {
			t.Errorf("%s = %q, want %q", name, status[name], expected)
		}
	}
	for _, result := range results {
		if result.Name == "selinux" && (!strings.Contains(result.Detail, "container SELinux policy") ||
			!strings.Contains(result.Detail, "explicit private/shared policy") ||
			!strings.Contains(result.Detail, "persists")) {
			t.Errorf("SELinux warning does not explain the explicit, persistent mount policy: %+v", result)
		}
	}
	if text := FormatCheckResults(results); !strings.Contains(text, "[fail] containerd") {
		t.Fatalf("report=%s", text)
	}

	// Without iptables, Docker's DROP policy cannot be worked around.
	none := func(string) (string, error) { return "", errors.New("not found") }
	for _, result := range CheckHost(HostCheckConfig{Root: root, lookPath: none}) {
		if result.Name == "docker" && result.Status != CheckFail {
			t.Fatalf("docker without iptables: %+v", result)
		}
	}
}

func TestHostCheckKernelModules(t *testing.T) {
	check := func(t *testing.T, dep, builtin string, loaded ...string) CheckResult {
		t.Helper()
		root := t.TempDir()
		files := map[string]string{
			"proc/sys/kernel/osrelease":                       "7.3.5-1-default\n",
			"usr/lib/modules/7.3.5-1-default/modules.dep":     dep,
			"usr/lib/modules/7.3.5-1-default/modules.builtin": builtin,
		}
		for _, module := range loaded {
			files["sys/module/"+module+"/refcnt"] = "1"
		}
		for name, content := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, result := range CheckHost(HostCheckConfig{Root: root}) {
			if result.Name == "kernel modules" {
				return result
			}
		}
		t.Fatal("no kernel modules result")
		return CheckResult{}
	}

	// openSUSE's kernel-default-base: ipvlan is neither built in nor installed;
	// bridge is built in without a /sys/module entry.
	dep := "kernel/drivers/net/macvlan.ko.zst:\nkernel/net/8021q/8021q.ko.zst: kernel/net/802/garp.ko.zst\n" +
		"kernel/drivers/net/veth.ko.zst:\nkernel/net/netfilter/nf_nat.ko.zst: kernel/net/netfilter/nf_conntrack.ko.zst\n"
	result := check(t, dep, "kernel/net/bridge/bridge.ko\n", "macvlan", "8021q", "veth", "nf_nat")
	if result.Status != CheckWarn || !strings.Contains(result.Detail, "not available in kernel 7.3.5-1-default: ipvlan (") ||
		strings.Contains(result.Detail, "bridge") {
		t.Fatalf("missing ipvlan: %+v", result)
	}

	result = check(t, dep+"kernel/drivers/net/ipvlan/ipvlan.ko.zst:\n", "kernel/net/bridge/bridge.ko\n", "veth")
	if result.Status != CheckWarn || result.Detail != "not loaded yet: macvlan, ipvlan, 8021q, nf_nat (normally loaded automatically; if a network fails, try: sudo modprobe <name>)" {
		t.Fatalf("installed but not loaded: %+v", result)
	}

	// Without bridge the default NAT network cannot work.
	result = check(t, dep+"kernel/drivers/net/ipvlan/ipvlan.ko.zst:\n", "", "macvlan", "ipvlan", "8021q", "veth", "nf_nat")
	if result.Status != CheckFail || !strings.Contains(result.Detail, ": bridge (") {
		t.Fatalf("missing bridge: %+v", result)
	}
}
