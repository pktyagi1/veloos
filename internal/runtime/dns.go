// VeloOS DNS runs in the daemon, with a loopback-only listener in each
// container network namespace. A namespace-local socket works for NAT, macvlan
// and ipvlan without exposing DNS on a host or LAN interface.
package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netns"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	containerDNSAddress = "127.0.0.53:53"
	dnsTimeout          = 3 * time.Second
	dnsMaxInFlight      = 128
	dnsMaxPacket        = 65535
	dnsUDPQuerySize     = 4096
	dnsRecordTTL        = 5
)

// dnsService owns namespace listeners and the current network-scoped inventory.
type dnsService struct {
	mu        sync.RWMutex
	listeners map[string]*dnsListener
	records   map[string]map[string][4]byte
	limit     chan struct{}
}

type dnsListener struct {
	service   *dnsService
	id        string
	network   string
	namespace string
	udp       net.PacketConn
	tcp       net.Listener
}

func newDNSService() *dnsService {
	return &dnsService{
		listeners: make(map[string]*dnsListener),
		records:   make(map[string]map[string][4]byte),
		limit:     make(chan struct{}, dnsMaxInFlight),
	}
}

// inNetworkNamespace confines setns to a dedicated OS thread. If restoring
// the original namespace fails, the still-locked thread is discarded by Go.
func inNetworkNamespace(path string, fn func() error) error {
	result := make(chan error, 1)
	go func() {
		goruntime.LockOSThread()
		original, err := netns.Get()
		if err != nil {
			goruntime.UnlockOSThread()
			result <- err
			return
		}
		defer original.Close()
		target, err := netns.GetFromPath(path)
		if err != nil {
			goruntime.UnlockOSThread()
			result <- err
			return
		}
		defer target.Close()
		if err := netns.Set(target); err != nil {
			goruntime.UnlockOSThread()
			result <- err
			return
		}
		callErr := fn()
		if err := netns.Set(original); err != nil {
			result <- errors.Join(callErr, fmt.Errorf("restore network namespace: %w", err))
			return
		}
		goruntime.UnlockOSThread()
		result <- callErr
	}()
	return <-result
}

func (d *dnsService) close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var errs []error
	for id, listener := range d.listeners {
		errs = append(errs, listener.udp.Close(), listener.tcp.Close())
		delete(d.listeners, id)
	}
	return errors.Join(errs...)
}

// remove withdraws a stopped container's record before its namespace and IP
// can be reused by another container.
func (d *dnsService) remove(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, records := range d.records {
		delete(records, id)
	}
	listener, exists := d.listeners[id]
	if !exists {
		return nil
	}
	delete(d.listeners, id)
	return errors.Join(listener.udp.Close(), listener.tcp.Close())
}

// sync publishes a consistent snapshot and adds/removes namespace listeners.
// The caller serializes lifecycle operations with Containerd.mutation.
func (c *Containerd) syncDNS(users map[string][]networkUser) error {
	if c.dns == nil {
		return nil
	}
	records := make(map[string]map[string][4]byte)
	wanted := make(map[string]networkUser)
	networks := make(map[string]string)
	for network, members := range users {
		for _, member := range members {
			ip := net.ParseIP(member.ip).To4()
			if member.netns == "" || ip == nil {
				continue
			}
			if _, err := os.Stat(member.netns); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return fmt.Errorf("inspect DNS namespace for %s: %w", member.id, err)
			}
			if records[network] == nil {
				records[network] = make(map[string][4]byte)
			}
			var address [4]byte
			copy(address[:], ip)
			records[network][member.id] = address
			wanted[member.id] = member
			networks[member.id] = network
		}
	}
	d := c.dns
	var problems []error
	d.mu.Lock()
	d.records = records
	for id, listener := range d.listeners {
		member, exists := wanted[id]
		if !exists || listener.namespace != member.netns || listener.network != networks[id] {
			delete(d.listeners, id)
			if err := errors.Join(listener.udp.Close(), listener.tcp.Close()); err != nil {
				problems = append(problems, fmt.Errorf("close DNS for %s: %w", id, err))
			}
		}
	}
	d.mu.Unlock()
	for id, member := range wanted {
		d.mu.RLock()
		_, exists := d.listeners[id]
		d.mu.RUnlock()
		if !exists {
			listener := &dnsListener{service: d, id: id, network: networks[id], namespace: member.netns}
			err := inNetworkNamespace(member.netns, func() error {
				var err error
				listener.udp, err = net.ListenPacket("udp4", containerDNSAddress)
				if err != nil {
					return err
				}
				listener.tcp, err = net.Listen("tcp4", containerDNSAddress)
				if err != nil {
					return errors.Join(err, listener.udp.Close())
				}
				return nil
			})
			if err != nil {
				if listener.udp != nil {
					listener.udp.Close()
				}
				if listener.tcp != nil {
					listener.tcp.Close()
				}
				problems = append(problems, fmt.Errorf("start DNS for container %s: %w", id, err))
				continue
			}
			d.mu.Lock()
			d.listeners[id] = listener
			d.mu.Unlock()
			go listener.serveUDP()
			go listener.serveTCP()
		}
		content := embeddedResolvConf(containerResolvConf())
		current, err := os.ReadFile(filepath.Join(c.containerStateDirectory(id), "resolv.conf"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			problems = append(problems, fmt.Errorf("read container resolver for %s: %w", id, err))
			continue
		}
		if string(current) != content {
			if err := c.writeGeneratedFile(id, "resolv.conf", content); err != nil {
				problems = append(problems, err)
			}
		}
	}
	return errors.Join(problems...)
}

// embeddedResolvConf preserves the host's search/options settings but never
// falls back directly to upstream servers, which could leak private names.
func embeddedResolvConf(upstream string) string {
	var result strings.Builder
	result.WriteString("nameserver 127.0.0.53\n")
	for _, line := range strings.Split(upstream, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && (fields[0] == "search" || fields[0] == "options") {
			result.WriteString(strings.Join(fields, " ") + "\n")
		}
	}
	return result.String()
}

func (l *dnsListener) serveUDP() {
	defer l.listenerExited()
	buffer := make([]byte, dnsUDPQuerySize)
	for {
		n, addr, err := l.udp.ReadFrom(buffer)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				slog.Error("DNS UDP listener failed", "container", l.id, "error", err)
			}
			return
		}
		select {
		case l.service.limit <- struct{}{}:
			packet := append([]byte(nil), buffer[:n]...)
			go func() {
				defer func() { <-l.service.limit }()
				response := l.answer(packet, false)
				if response != nil {
					if _, err := l.udp.WriteTo(response, addr); err != nil && !errors.Is(err, net.ErrClosed) {
						slog.Warn("DNS UDP response failed", "container", l.id, "error", err)
					}
				}
			}()
		default:
			slog.Warn("DNS concurrency limit reached", "container", l.id)
		}
	}
}

func (l *dnsListener) serveTCP() {
	defer l.listenerExited()
	for {
		conn, err := l.tcp.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				slog.Error("DNS TCP listener failed", "container", l.id, "error", err)
			}
			return
		}
		select {
		case l.service.limit <- struct{}{}:
			go func() {
				defer func() { <-l.service.limit }()
				defer conn.Close()
				for {
					if err := conn.SetDeadline(time.Now().Add(dnsTimeout)); err != nil {
						slog.Warn("DNS TCP deadline failed", "error", err)
						return
					}
					query, err := readDNSFrame(conn)
					if err != nil {
						return
					}
					response := l.answer(query, true)
					if response == nil || writeDNSFrame(conn, response) != nil {
						return
					}
				}
			}()
		default:
			conn.Close()
			slog.Warn("DNS concurrency limit reached", "container", l.id)
		}
	}
}

// listenerExited removes both sockets so the supervisor can recreate them if
// either receive loop fails. A deliberately removed listener is ignored.
func (l *dnsListener) listenerExited() {
	d := l.service
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listeners[l.id] != l {
		return
	}
	delete(d.listeners, l.id)
	for _, err := range []error{l.udp.Close(), l.tcp.Close()} {
		if err != nil && !errors.Is(err, net.ErrClosed) {
			slog.Warn("close failed DNS listener", "container", l.id, "error", err)
		}
	}
}

func readDNSFrame(r io.Reader) ([]byte, error) {
	var prefix [2]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, err
	}
	message := make([]byte, binary.BigEndian.Uint16(prefix[:]))
	_, err := io.ReadFull(r, message)
	return message, err
}

func writeDNSFrame(w io.Writer, message []byte) error {
	if len(message) > dnsMaxPacket {
		return fmt.Errorf("DNS response too large: %d bytes", len(message))
	}
	frame := make([]byte, 2+len(message))
	binary.BigEndian.PutUint16(frame[:2], uint16(len(message)))
	copy(frame[2:], message)
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

// answer serves names in this listener's network and forwards all other names.
// The .veloos suffix is reserved and never forwarded upstream.
func (l *dnsListener) answer(query []byte, tcp bool) []byte {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil || header.Response || header.OpCode != 0 {
		return nil
	}
	questions, err := parser.AllQuestions()
	if err != nil || len(questions) != 1 {
		return nil
	}
	question := questions[0]
	name := strings.ToLower(question.Name.String())
	short := strings.TrimSuffix(name, ".")
	reserved := strings.HasSuffix(short, ".veloos") || short == "veloos"
	if reserved {
		short = strings.TrimSuffix(short, ".veloos")
	}
	l.service.mu.RLock()
	ip, found := l.service.records[l.network][short]
	l.service.mu.RUnlock()
	if found || reserved {
		response := dnsmessage.Message{Header: dnsmessage.Header{
			ID: header.ID, Response: true, Authoritative: true,
			RecursionDesired: header.RecursionDesired, RecursionAvailable: true,
		}, Questions: questions}
		if !found {
			response.Header.RCode = dnsmessage.RCodeNameError
		} else if question.Type == dnsmessage.TypeA && question.Class == dnsmessage.ClassINET {
			response.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: dnsRecordTTL},
				Body:   &dnsmessage.AResource{A: ip},
			}}
		}
		data, err := response.Pack()
		if err != nil {
			slog.Error("build DNS answer", "container", l.id, "error", err)
			return nil
		}
		return data
	}
	response, err := l.forward(query, tcp)
	if err == nil {
		return response
	}
	slog.Warn("DNS upstream failed", "container", l.id, "error", err)
	failure := dnsmessage.Message{Header: dnsmessage.Header{ID: header.ID, Response: true,
		RecursionDesired: header.RecursionDesired, RecursionAvailable: true, RCode: dnsmessage.RCodeServerFailure}, Questions: questions}
	data, err := failure.Pack()
	if err != nil {
		slog.Error("build DNS failure", "error", err)
		return nil
	}
	return data
}

// forward creates the upstream socket in the container's namespace, preserving
// its normal routing, firewall and LAN/VLAN access rather than using the host.
func (l *dnsListener) forward(query []byte, tcp bool) ([]byte, error) {
	var lastErr error
	for _, line := range strings.Split(containerResolvConf(), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "nameserver" {
			continue
		}
		protocol := "udp"
		if tcp {
			protocol = "tcp"
		}
		var conn net.Conn
		err := inNetworkNamespace(l.namespace, func() error {
			var err error
			ctx, cancel := context.WithTimeout(context.Background(), dnsTimeout)
			defer cancel()
			conn, err = (&net.Dialer{}).DialContext(ctx, protocol, net.JoinHostPort(fields[1], "53"))
			return err
		})
		if err != nil {
			if conn != nil {
				conn.Close()
			}
			lastErr = err
			continue
		}
		if err := conn.SetDeadline(time.Now().Add(dnsTimeout)); err != nil {
			conn.Close()
			lastErr = err
			continue
		}
		var response []byte
		if tcp {
			err = writeDNSFrame(conn, query)
			if err == nil {
				response, err = readDNSFrame(conn)
			}
		} else {
			_, err = conn.Write(query)
			if err == nil {
				response = make([]byte, dnsMaxPacket)
				var n int
				n, err = conn.Read(response)
				response = response[:n]
			}
		}
		conn.Close()
		if err == nil {
			return response, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no usable upstream DNS server")
	}
	return nil, lastErr
}
