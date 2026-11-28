// Opt-in DNS test in disposable network namespaces; no host firewall, physical
// interface or existing containerd workload is modified.
package runtime

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/net/dns/dnsmessage"
)

func TestLiveContainerDNSNamespaces(t *testing.T) {
	if os.Getenv("VELOOS_TEST_DNS") != "1" || os.Geteuid() != 0 {
		t.Skip("set VELOOS_TEST_DNS=1 and run as root")
	}
	t.Setenv("VELOOS_TEST_FIREWALL", "1")
	first, firstName := testNamespace(t)
	second, secondName := testNamespace(t)
	third, thirdName := testNamespace(t)
	for _, ns := range []netns.NsHandle{first, second, third} {
		handle, err := netlink.NewHandleAt(ns)
		if err != nil {
			t.Fatal(err)
		}
		loop, err := handle.LinkByName("lo")
		if err == nil {
			err = handle.LinkSetUp(loop)
		}
		if err == nil && ns == first {
			addr, parseErr := netlink.ParseAddr("192.0.2.53/32")
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			err = handle.AddrAdd(loop, addr)
		}
		handle.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	firstPath := "/var/run/netns/" + firstName
	secondPath := "/var/run/netns/" + secondName
	thirdPath := "/var/run/netns/" + thirdName

	// The fake upstream is reachable only inside the first namespace. If the
	// proxy accidentally uses the host network, these checks cannot pass.
	var udp net.PacketConn
	var tcp net.Listener
	if err := inNetworkNamespace(firstPath, func() error {
		var err error
		udp, err = net.ListenPacket("udp4", "192.0.2.53:53")
		if err != nil {
			return err
		}
		tcp, err = net.Listen("tcp4", "192.0.2.53:53")
		if err != nil {
			udp.Close()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { udp.Close(); tcp.Close() })
	respond := func(query []byte) []byte {
		var msg dnsmessage.Message
		if err := msg.Unpack(query); err != nil || len(msg.Questions) != 1 {
			return nil
		}
		msg.Header.Response = true
		msg.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: msg.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 10},
			Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 99}},
		}}
		data, _ := msg.Pack()
		return data
	}
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, addr, err := udp.ReadFrom(buffer)
			if err != nil {
				return
			}
			if _, err := udp.WriteTo(respond(buffer[:n]), addr); err != nil {
				return
			}
		}
	}()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				query, err := readDNSFrame(conn)
				if err == nil {
					_ = writeDNSFrame(conn, respond(query))
				}
			}()
		}
	}()
	resolver := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(resolver, []byte("nameserver 192.0.2.53\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldPaths := hostResolvConfPaths
	hostResolvConfPaths = []string{resolver}
	t.Cleanup(func() { hostResolvConfPaths = oldPaths })
	c := &Containerd{stateDirectory: t.TempDir(), dns: newDNSService()}
	t.Cleanup(func() {
		if err := c.dns.close(); err != nil {
			t.Errorf("close DNS: %v", err)
		}
	})
	users := map[string][]networkUser{
		"nat": {{id: "web", netns: firstPath, ip: "10.0.0.2"}, {id: "api", netns: secondPath, ip: "10.0.0.3"}},
		"lan": {{id: "db", netns: thirdPath, ip: "192.0.2.20"}},
	}
	if err := c.writeGeneratedFile("web", "resolv.conf", "nameserver 192.0.2.53\n"); err != nil {
		t.Fatal(err)
	}
	resolvPath := filepath.Join(c.containerStateDirectory("web"), "resolv.conf")
	originalFile, err := os.Stat(resolvPath)
	if err != nil {
		t.Fatal(err)
	}
	var conflict net.PacketConn
	if err := inNetworkNamespace(thirdPath, func() error {
		var err error
		conflict, err = net.ListenPacket("udp4", containerDNSAddress)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conflict.Close() })
	if err := c.syncDNS(users); err == nil {
		t.Fatal("expected listener conflict")
	}
	c.dns.mu.RLock()
	_, firstReady := c.dns.listeners["web"]
	_, secondReady := c.dns.listeners["api"]
	c.dns.mu.RUnlock()
	if !firstReady || !secondReady {
		t.Fatal("one listener failure prevented other namespaces from being reconciled")
	}
	if err := conflict.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.syncDNS(users); err != nil {
		t.Fatal(err)
	}
	updatedFile, err := os.Stat(resolvPath)
	if err != nil || !os.SameFile(originalFile, updatedFile) {
		t.Fatalf("resolver bind-mount inode changed: %v", err)
	}
	content, err := os.ReadFile(resolvPath)
	if err != nil || string(content) != "nameserver 127.0.0.53\n" {
		t.Fatalf("resolver content %q: %v", content, err)
	}
	query := func(path, protocol, name string) dnsmessage.Message {
		t.Helper()
		request := dnsQuestion(t, name, dnsmessage.TypeA)
		var conn net.Conn
		if err := inNetworkNamespace(path, func() error {
			var err error
			conn, err = net.DialTimeout(protocol, containerDNSAddress, time.Second)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var response []byte
		if protocol == "tcp4" {
			if err := writeDNSFrame(conn, request); err != nil {
				t.Fatal(err)
			}
			var err error
			response, err = readDNSFrame(conn)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := conn.Write(request); err != nil {
				t.Fatal(err)
			}
			response = make([]byte, 4096)
			n, err := conn.Read(response)
			if err != nil {
				t.Fatal(err)
			}
			response = response[:n]
		}
		return parseDNSAnswer(t, response)
	}
	for _, protocol := range []string{"udp4", "tcp4"} {
		answer := query(firstPath, protocol, "api.veloos.")
		if len(answer.Answers) != 1 || answer.Answers[0].Body.(*dnsmessage.AResource).A != [4]byte{10, 0, 0, 3} {
			t.Fatalf("%s same-network answer: %+v", protocol, answer)
		}
		answer = query(firstPath, protocol, "db.veloos.")
		if answer.Header.RCode != dnsmessage.RCodeNameError {
			t.Fatalf("%s cross-network answer: %+v", protocol, answer)
		}
		answer = query(firstPath, protocol, "example.test.")
		if len(answer.Answers) != 1 || answer.Answers[0].Body.(*dnsmessage.AResource).A != [4]byte{192, 0, 2, 99} {
			t.Fatalf("%s upstream answer: %+v", protocol, answer)
		}
		answer = query(thirdPath, protocol, "db.veloos.")
		if len(answer.Answers) != 1 || answer.Answers[0].Body.(*dnsmessage.AResource).A != [4]byte{192, 0, 2, 20} {
			t.Fatalf("%s LAN answer: %+v", protocol, answer)
		}
		answer = query(thirdPath, protocol, "web.veloos.")
		if answer.Header.RCode != dnsmessage.RCodeNameError {
			t.Fatalf("%s cross-network LAN answer: %+v", protocol, answer)
		}
	}
	if answer := query(secondPath, "udp4", "example.test."); answer.Header.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("unreachable upstream did not return SERVFAIL: %+v", answer)
	}
	c.dns.mu.RLock()
	listener := c.dns.listeners["web"]
	c.dns.mu.RUnlock()
	if err := listener.udp.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		c.dns.mu.RLock()
		_, exists := c.dns.listeners["web"]
		c.dns.mu.RUnlock()
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed listener was not removed")
		}
		time.Sleep(time.Millisecond)
	}
	if err := c.syncDNS(users); err != nil {
		t.Fatalf("restore failed listener: %v", err)
	}
	if answer := query(firstPath, "udp4", "api.veloos."); len(answer.Answers) != 1 {
		t.Fatalf("recovered listener: %+v", answer)
	}
	if err := c.dns.close(); err != nil {
		t.Fatalf("close for daemon restart: %v", err)
	}
	c.dns = newDNSService()
	if err := c.syncDNS(users); err != nil {
		t.Fatalf("restore after daemon restart: %v", err)
	}
	if answer := query(firstPath, "tcp4", "api.veloos."); len(answer.Answers) != 1 {
		t.Fatalf("listener after daemon restart: %+v", answer)
	}
	if err := c.dns.remove("api"); err != nil {
		t.Fatal(err)
	}
	answer := query(firstPath, "udp4", "api.veloos.")
	if answer.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("stopped container still resolves: %+v", answer)
	}
}
