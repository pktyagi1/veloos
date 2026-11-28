// Opt-in live tests for named networks (see server_live_test.go for how to
// run them). They create real bridges, VLAN links, container interfaces and
// firewall rules, and remove all of them again at the end.
package api

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/pktyagi1/veloos/internal/runtime"
)

// createNetwork creates a network through the API and registers a cleanup
// that deletes it. Call it BEFORE creating the containers that use it:
// cleanups run in reverse order, so the containers are deleted first.
func (e *liveEnvironment) createNetwork(t *testing.T, spec runtime.NetworkSpec) runtime.NetworkInfo {
	t.Helper()
	body, _ := json.Marshal(spec)
	if response := request(e.handler, http.MethodPost, "/api/v1/networks", string(body), e.cookie, e.csrf); response.Code != http.StatusNoContent {
		t.Fatalf("create network %s: status=%d body=%s", spec.Name, response.Code, response.Body.String())
	}
	t.Cleanup(func() {
		response := request(e.handler, http.MethodDelete, "/api/v1/networks/"+spec.Name, "", e.cookie, e.csrf)
		if response.Code != http.StatusNoContent && response.Code != http.StatusNotFound {
			t.Errorf("delete network %s during cleanup: status=%d body=%s", spec.Name, response.Code, response.Body.String())
		}
	})
	return e.network(t, spec.Name)
}

// network returns one network from GET /api/v1/networks.
func (e *liveEnvironment) network(t *testing.T, name string) runtime.NetworkInfo {
	t.Helper()
	response := request(e.handler, http.MethodGet, "/api/v1/networks", "", e.cookie, "")
	var output struct {
		Networks []runtime.NetworkInfo `json:"networks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &output); err != nil {
		t.Fatal(err)
	}
	for _, item := range output.Networks {
		if item.Name == name {
			return item
		}
	}
	t.Fatalf("network %s not listed: %s", name, response.Body.String())
	return runtime.NetworkInfo{}
}

// expectStatus sends a JSON request and checks only the HTTP status.
func (e *liveEnvironment) expectStatus(t *testing.T, method, path string, input any, want int) {
	t.Helper()
	body, _ := json.Marshal(input)
	if response := request(e.handler, method, path, string(body), e.cookie, e.csrf); response.Code != want {
		t.Fatalf("%s %s: status=%d (want %d) body=%s", method, path, response.Code, want, response.Body.String())
	}
}

// startWebServer creates and starts a busybox web server with a fixed IP and
// returns its ID.
func (e *liveEnvironment) startWebServer(t *testing.T, prefix, network, ip string) string {
	t.Helper()
	id := uniqueID(prefix)
	e.create(t, runtime.CreateRequest{ID: id, Image: liveImage,
		Args:     []string{"/bin/sh", "-c", "mkdir -p /www && echo served-by-" + ip + " > /www/index.html && exec httpd -f -p 80 -h /www"},
		Settings: runtime.Settings{Network: network, StaticIP: ip},
	})
	e.action(t, http.MethodPost, "/api/v1/containers/"+id+"/start", http.StatusNoContent)
	return id
}

// probe starts a container that tries to fetch http://target/ a few times and
// reports REACH-OK or REACH-FAIL in its logs. It returns true for REACH-OK.
func (e *liveEnvironment) probe(t *testing.T, prefix, network, target string, attempts int) bool {
	t.Helper()
	id := uniqueID(prefix)
	script := fmt.Sprintf(`i=0; while [ $i -lt %d ]; do
  if wget -q -T 1 -O - http://%s/ | grep -q served-by; then echo REACH-OK; exit 0; fi
  i=$((i+1)); sleep 0.5
done; echo REACH-FAIL`, attempts, target)
	e.create(t, runtime.CreateRequest{ID: id, Image: liveImage, Args: []string{"/bin/sh", "-c", script},
		Settings: runtime.Settings{Network: network}})
	e.action(t, http.MethodPost, "/api/v1/containers/"+id+"/start", http.StatusNoContent)
	var output string
	waitFor(t, time.Duration(attempts)*2*time.Second+10*time.Second, "probe "+id+" to finish", func() (bool, string) {
		output = e.logs(t, id)
		return strings.Contains(output, "REACH-"), output
	})
	return strings.Contains(output, "REACH-OK")
}

// TestLiveNATNetworksIsolationAndStaticIP checks two NAT networks: containers
// on the same network talk (also via a static IP); containers on different
// networks cannot; and networks in use cannot be edited or deleted.
func TestLiveNATNetworksIsolationAndStaticIP(t *testing.T) {
	live := newLiveEnvironment(t)
	suffix := strings.ToLower(rand6())
	front := live.createNetwork(t, runtime.NetworkSpec{Name: "vt-front-" + suffix, Driver: runtime.DriverNAT, Subnet: "10.88.1.0/24"})
	back := live.createNetwork(t, runtime.NetworkSpec{Name: "vt-back-" + suffix, Driver: runtime.DriverNAT, Subnet: "10.88.2.0/24"})
	t.Logf("networks %s (%s) and %s (%s)", front.Name, front.Bridge, back.Name, back.Bridge)

	// Static IPs must be outside the automatic pool (10.88.1.2-127) ...
	live.expectStatus(t, http.MethodPost, "/api/v1/containers",
		runtime.CreateRequest{ID: uniqueID("veloos-inpool"), Image: liveImage, Settings: runtime.Settings{Network: front.Name, StaticIP: "10.88.1.20"}},
		http.StatusBadRequest)

	live.startWebServer(t, "veloos-web", front.Name, "10.88.1.200")
	item := live.network(t, front.Name)
	if len(item.Connected) != 1 {
		t.Fatalf("front network should show one connected container: %+v", item)
	}

	// ... and unique within the network.
	live.expectStatus(t, http.MethodPost, "/api/v1/containers",
		runtime.CreateRequest{ID: uniqueID("veloos-dupip"), Image: liveImage, Settings: runtime.Settings{Network: front.Name, StaticIP: "10.88.1.200"}},
		http.StatusConflict)

	if !live.probe(t, "veloos-same", front.Name, "10.88.1.200", 20) {
		t.Fatal("a container on the same network could not reach the static IP")
	}
	t.Log("same network: reachable")
	if live.probe(t, "veloos-other", back.Name, "10.88.1.200", 6) {
		t.Fatal("a container on another network reached the server: isolation is broken")
	}
	t.Log("other network: blocked by isolation rules")

	// A network in use cannot be edited or deleted.
	edited := front.NetworkSpec
	edited.Subnet, edited.Gateway, edited.RangeStart, edited.RangeEnd = "10.88.3.0/24", "", "", ""
	live.expectStatus(t, http.MethodPut, "/api/v1/networks/"+front.Name, edited, http.StatusConflict)
	live.expectStatus(t, http.MethodDelete, "/api/v1/networks/"+front.Name, nil, http.StatusConflict)
	live.expectStatus(t, http.MethodDelete, "/api/v1/networks/default", nil, http.StatusConflict)

	// An unused network can be edited; its bridge is rebuilt on next use.
	unused := live.createNetwork(t, runtime.NetworkSpec{Name: "vt-spare-" + suffix, Driver: runtime.DriverNAT, Subnet: "10.88.4.0/24"})
	edited = unused.NetworkSpec
	edited.Subnet, edited.Gateway, edited.RangeStart, edited.RangeEnd = "10.88.5.0/24", "", "", ""
	live.expectStatus(t, http.MethodPut, "/api/v1/networks/"+unused.Name, edited, http.StatusNoContent)
	if got := live.network(t, unused.Name); got.Subnet != "10.88.5.0/24" || got.Gateway != "10.88.5.1" || got.Bridge != unused.Bridge {
		t.Fatalf("edited network: %+v", got)
	}
}

// TestLiveLANNetworksOnVLANs checks macvlan and ipvlan LAN networks, each on
// its own 802.1Q VLAN of a throw-away dummy NIC, so the real LAN is untouched.
func TestLiveLANNetworksOnVLANs(t *testing.T) {
	live := newLiveEnvironment(t)
	suffix := strings.ToLower(rand6())
	parent := "vtd" + suffix // at most 15 characters
	if output, err := exec.Command("ip", "link", "add", parent, "type", "dummy").CombinedOutput(); err != nil {
		t.Skipf("cannot create a dummy NIC (is the dummy module available?): %v %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", parent).Run() })
	if output, err := exec.Command("ip", "link", "set", parent, "up").CombinedOutput(); err != nil {
		t.Fatalf("bring up %s: %v %s", parent, err, output)
	}

	for index, driver := range []string{runtime.DriverIPvlan, runtime.DriverMacvlan} {
		t.Run(driver, func(t *testing.T) {
			vlan := 42 + index
			subnet := fmt.Sprintf("192.0.%d.", 2+index) // documentation ranges, never routed
			lan := live.createNetwork(t, runtime.NetworkSpec{
				Name: "vt-" + driver + "-" + suffix, Driver: driver, Subnet: subnet + "0/24", Gateway: subnet + "1",
				RangeStart: subnet + "100", RangeEnd: subnet + "120", Parent: parent, VLAN: vlan,
			})
			// The VLAN link is created when the first container starts.
			live.startWebServer(t, "veloos-lan", lan.Name, subnet+"50")
			vlanLink := fmt.Sprintf("%s.%d", parent, vlan)
			if _, err := net.InterfaceByName(vlanLink); err != nil {
				t.Fatalf("VLAN link %s missing: %v", vlanLink, err)
			}
			if !live.probe(t, "veloos-lanpeer", lan.Name, subnet+"50", 20) {
				t.Fatalf("%s: containers on the same LAN network could not talk", driver)
			}
			t.Logf("%s on %s: containers talk over the VLAN", driver, vlanLink)
		})
	}
}

// rand6 returns six random characters for short, unique network names.
func rand6() string {
	return uniqueID("x")[2:8]
}

// watch starts a container that tries http://target/ forever and logs one
// numbered line per attempt: "R<n> OK" or "R<n> FAIL". It returns its ID.
func (e *liveEnvironment) watch(t *testing.T, prefix, network, target string) string {
	t.Helper()
	id := uniqueID(prefix)
	script := fmt.Sprintf(`trap 'exit 0' TERM; n=0; while true; do n=$((n+1))
  if wget -q -T 1 -O - http://%s/ 2>/dev/null | grep -q served-by; then echo "R$n OK"; else echo "R$n FAIL"; fi
  sleep 0.3; done`, target)
	e.create(t, runtime.CreateRequest{ID: id, Image: liveImage, Args: []string{"/bin/sh", "-c", script},
		Settings: runtime.Settings{Network: network}})
	e.action(t, http.MethodPost, "/api/v1/containers/"+id+"/start", http.StatusNoContent)
	return id
}

// watchResults parses the watcher's log into attempt number -> "OK"/"FAIL".
func watchResults(logs string) (last int, results map[int]string) {
	results = map[int]string{}
	for _, line := range strings.Split(logs, "\n") {
		var n int
		var result string
		if _, err := fmt.Sscanf(strings.TrimSpace(line), "R%d %s", &n, &result); err == nil {
			results[n] = result
			last = max(last, n)
		}
	}
	return last, results
}

// expectWatch waits until the watcher's three newest attempts, all made after
// this call, report want. Earlier attempts may still show the old state.
func (e *liveEnvironment) expectWatch(t *testing.T, id, want, why string) {
	t.Helper()
	start, _ := watchResults(e.logs(t, id))
	waitFor(t, 30*time.Second, why, func() (bool, string) {
		last, results := watchResults(e.logs(t, id))
		if last < start+4 {
			return false, fmt.Sprintf("only %d new attempts", last-start)
		}
		for n := last - 2; n <= last; n++ {
			if results[n] != want {
				return false, fmt.Sprintf("attempt %d: %s", n, results[n])
			}
		}
		return true, ""
	})
}

// run runs a host command and fails the test on error.
func run(t *testing.T, name string, arguments ...string) {
	t.Helper()
	if output, err := exec.Command(name, arguments...).CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v %s", name, strings.Join(arguments, " "), err, output)
	}
}

func trustLiveTestInterface(t *testing.T, name string) {
	t.Helper()
	output, err := exec.Command("firewall-cmd", "--state").CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "running" {
		return
	}
	run(t, "firewall-cmd", "--zone=trusted", "--add-interface="+name)
	t.Cleanup(func() {
		if output, err := exec.Command("firewall-cmd", "--zone=trusted", "--remove-interface="+name).CombinedOutput(); err != nil {
			t.Errorf("remove live-test interface %s from firewalld trusted zone: %v %s", name, err, output)
		}
	})
}

// TestLiveLANNetworksIsolated checks isolation between two LAN networks that
// share ONE NIC and VLAN, so the physical network cannot separate them, and
// between a NAT network and a LAN network.
//
// To make "blocked" meaningful, a host interface on the VLAN acts as the LAN
// router between both subnets (like a home router would). Each check first
// shows the traffic is blocked, then removes VeloOS's rules to prove the path
// really works, then checks that velod puts the rules back.
func TestLiveLANNetworksIsolated(t *testing.T) {
	live := newLiveEnvironment(t)
	suffix := strings.ToLower(rand6())
	parent := "vti" + suffix
	if output, err := exec.Command("ip", "link", "add", parent, "type", "dummy").CombinedOutput(); err != nil {
		t.Skipf("cannot create a dummy NIC (is the dummy module available?): %v %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", parent).Run() })
	run(t, "ip", "link", "set", parent, "up")
	trustLiveTestInterface(t, parent)

	const vlan = 46
	office := live.createNetwork(t, runtime.NetworkSpec{Name: "vt-office-" + suffix, Driver: runtime.DriverMacvlan,
		Subnet: "192.0.2.0/24", Gateway: "192.0.2.1", RangeStart: "192.0.2.100", RangeEnd: "192.0.2.120", Parent: parent, VLAN: vlan})
	lab := live.createNetwork(t, runtime.NetworkSpec{Name: "vt-lab-" + suffix, Driver: runtime.DriverMacvlan,
		Subnet: "198.51.100.0/24", Gateway: "198.51.100.1", RangeStart: "198.51.100.100", RangeEnd: "198.51.100.120", Parent: parent, VLAN: vlan})
	trustLiveTestInterface(t, fmt.Sprintf("%s.%d", parent, vlan))

	server := live.startWebServer(t, "veloos-office", office.Name, "192.0.2.50")

	// The "router": a macvlan on the same VLAN link holding both gateways.
	router := "vtr" + suffix
	run(t, "ip", "link", "add", router, "link", fmt.Sprintf("%s.%d", parent, vlan), "type", "macvlan", "mode", "bridge")
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", router).Run() })
	trustLiveTestInterface(t, router)
	run(t, "ip", "addr", "add", "192.0.2.1/24", "dev", router)
	run(t, "ip", "addr", "add", "198.51.100.1/24", "dev", router)
	run(t, "ip", "link", "set", router, "up")

	// resync makes velod reinstall every isolation rule, exactly like creating
	// a network after containers are running does.
	resyncs := 0
	resync := func() {
		resyncs++
		live.createNetwork(t, runtime.NetworkSpec{Name: fmt.Sprintf("vt-r%d-%s", resyncs, suffix), Driver: runtime.DriverNAT, Subnet: fmt.Sprintf("10.89.%d.0/24", resyncs)})
	}

	// ---- LAN to LAN, same NIC and VLAN -----------------------------------
	watcher := live.watch(t, "veloos-labwatch", lab.Name, "192.0.2.50")
	live.expectWatch(t, watcher, "FAIL", "lab container to be blocked from the office network")
	t.Log("LAN to LAN: blocked")

	// Both ends drop the other subnet, so remove the rules in both containers.
	for _, id := range []string{watcher, server} {
		item, _ := liveContainer(t, live.handler, live.cookie, id)
		run(t, "nsenter", fmt.Sprintf("--net=/proc/%d/ns/net", item.PID), "nft", "delete", "table", "ip", "veloos")
	}
	live.expectWatch(t, watcher, "OK", "lab container to reach the office network once VeloOS's rules are removed")
	t.Log("LAN to LAN: the router path works without VeloOS's rules (so the block was ours)")

	resync()
	live.expectWatch(t, watcher, "FAIL", "velod to restore the rules inside the running LAN container")
	t.Log("LAN to LAN: rules restored in the running container")
	live.action(t, http.MethodPost, "/api/v1/containers/"+watcher+"/stop", http.StatusNoContent)

	// ---- NAT to LAN through the host --------------------------------------
	natWatcher := live.watch(t, "veloos-natwatch", runtime.DefaultNetwork, "192.0.2.50")
	live.expectWatch(t, natWatcher, "FAIL", "NAT container to be blocked from the LAN network")
	t.Log("NAT to LAN: blocked")

	// Remove only the isolation rules (NAT must keep working). The supervisor
	// would restore them within seconds, so pause it for this step.
	live.stopSupervisor()
	run(t, "nft", "flush", "chain", "ip", "veloos", "forward")
	live.expectWatch(t, natWatcher, "OK", "NAT container to reach the LAN container once VeloOS's host rules are removed")
	t.Log("NAT to LAN: the host path works without VeloOS's rules (so the block was ours)")

	live.startSupervisor()
	live.expectWatch(t, natWatcher, "FAIL", "the supervisor to restore the host rules")
	t.Log("NAT to LAN: host rules restored by the supervisor")
	live.action(t, http.MethodPost, "/api/v1/containers/"+natWatcher+"/stop", http.StatusNoContent)

	// The same network still works.
	if !live.probe(t, "veloos-officepeer", office.Name, "192.0.2.50", 20) {
		t.Fatal("containers on the same LAN network could not talk")
	}
	t.Log("same LAN network: reachable")
}
