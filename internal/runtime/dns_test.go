// DNS protocol and network-scoping tests do not require root or containerd.
package runtime

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func dnsQuestion(t *testing.T, name string, kind dnsmessage.Type) []byte {
	t.Helper()
	qname, err := dnsmessage.NewName(name)
	if err != nil {
		t.Fatal(err)
	}
	data, err := (&dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 42, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: qname, Type: kind, Class: dnsmessage.ClassINET}},
	}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func parseDNSAnswer(t *testing.T, data []byte) dnsmessage.Message {
	t.Helper()
	var message dnsmessage.Message
	if err := message.Unpack(data); err != nil {
		t.Fatal(err)
	}
	return message
}

func TestDNSNetworkScopedNames(t *testing.T) {
	service := newDNSService()
	service.records = map[string]map[string][4]byte{
		"front": {"web": {10, 0, 0, 2}},
		"back":  {"db": {10, 0, 1, 2}},
	}
	listener := &dnsListener{service: service, network: "front"}
	for _, name := range []string{"web.", "WEB.VELOOS."} {
		message := parseDNSAnswer(t, listener.answer(dnsQuestion(t, name, dnsmessage.TypeA), false))
		if message.Header.ID != 42 || len(message.Answers) != 1 {
			t.Fatalf("%s: %+v", name, message)
		}
		address, ok := message.Answers[0].Body.(*dnsmessage.AResource)
		if !ok || address.A != [4]byte{10, 0, 0, 2} {
			t.Fatalf("%s: %+v", name, message.Answers)
		}
	}
	for _, name := range []string{"db.veloos.", "missing.veloos."} {
		message := parseDNSAnswer(t, listener.answer(dnsQuestion(t, name, dnsmessage.TypeA), false))
		if message.Header.RCode != dnsmessage.RCodeNameError || len(message.Answers) != 0 {
			t.Fatalf("private name %s leaked: %+v", name, message)
		}
	}
	message := parseDNSAnswer(t, listener.answer(dnsQuestion(t, "web.veloos.", dnsmessage.TypeAAAA), false))
	if message.Header.RCode != dnsmessage.RCodeSuccess || len(message.Answers) != 0 {
		t.Fatalf("IPv6 answer on IPv4 network: %+v", message)
	}
	if err := service.remove("web"); err != nil {
		t.Fatal(err)
	}
	message = parseDNSAnswer(t, listener.answer(dnsQuestion(t, "web.veloos.", dnsmessage.TypeA), false))
	if message.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("stopped container still resolves: %+v", message)
	}
}

type shortDNSWriter struct{}

func (shortDNSWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestDNSFramingAndResolverConfig(t *testing.T) {
	var framed bytes.Buffer
	if err := writeDNSFrame(&framed, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	data, err := readDNSFrame(&framed)
	if err != nil || string(data) != "hello" {
		t.Fatalf("frame=%q error=%v", data, err)
	}
	if !errors.Is(writeDNSFrame(shortDNSWriter{}, []byte("hello")), io.ErrShortWrite) {
		t.Fatal("short DNS write was accepted")
	}
	if _, err := readDNSFrame(bytes.NewReader([]byte{0, 4, 'x'})); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated DNS frame: %v", err)
	}
	resolver := embeddedResolvConf("nameserver 192.0.2.1\nsearch example.test\noptions ndots:2\n")
	if resolver != "nameserver 127.0.0.53\nsearch example.test\noptions ndots:2\n" || strings.Contains(resolver, "192.0.2.1") {
		t.Fatalf("unexpected resolver: %q", resolver)
	}
}
