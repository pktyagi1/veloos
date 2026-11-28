// This file hands out IP addresses to containers ("IPAM": IP address
// management). It replaces the CNI "host-local" and "static" plugins.
//
// How it works:
//
//   - Every network has an automatic pool (range_start..range_end). A
//     container without a static IP gets the next free address after the one
//     handed out last, wrapping around at the end of the pool. Not reusing a
//     just-released address right away avoids stale ARP entries in other
//     containers and on the router.
//   - A container with a static IP gets exactly that address, unless another
//     container already holds it.
//   - Each address remembers which container holds it, so releasing is
//     "give back everything container X holds" and is safe to repeat.
//
// The records are saved in a small JSON file under /run. Linux empties /run on
// every boot, which is exactly right: after a reboot no container holds an
// address any more. While velod restarts (without a reboot) the file keeps
// running containers' addresses reserved.
package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
)

// ipamFile is the on-disk format of the allocator.
type ipamFile struct {
	Version int `json:"version"`
	// Networks maps a network name to its reserved addresses (IP -> container).
	Networks map[string]map[string]string `json:"networks"`
	// Last maps a network name to the address handed out most recently, so the
	// next automatic address starts after it.
	Last map[string]string `json:"last"`
}

// ipAllocator reserves addresses. It is safe for concurrent use.
type ipAllocator struct {
	mutex sync.Mutex
	path  string // "" keeps everything in memory (tests)
	data  ipamFile
}

// newIPAllocator loads the records from path, or starts empty.
func newIPAllocator(path string) (*ipAllocator, error) {
	allocator := &ipAllocator{path: path, data: ipamFile{Version: 1, Networks: map[string]map[string]string{}, Last: map[string]string{}}}
	if path == "" {
		return allocator, nil
	}
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return allocator, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read IP address records: %w", err)
	}
	if err := json.Unmarshal(content, &allocator.data); err != nil {
		return nil, fmt.Errorf("read IP address records from %s: %w", path, err)
	}
	if allocator.data.Networks == nil {
		allocator.data.Networks = map[string]map[string]string{}
	}
	if allocator.data.Last == nil {
		allocator.data.Last = map[string]string{}
	}
	return allocator, nil
}

// Allocate reserves an address on spec for container id and returns it.
// staticIP "" means "any free address from the pool". Asking again for the
// same container returns the address it already holds.
func (a *ipAllocator) Allocate(spec NetworkSpec, id, staticIP string) (net.IP, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	used := a.data.Networks[spec.Name]
	if used == nil {
		used = map[string]string{}
	}
	// A container holds at most one address per network. Keep it if it still
	// matches what is wanted (e.g. a retry after a failed start).
	for address, holder := range used {
		if holder != id {
			continue
		}
		if staticIP == "" || sameIP(address, staticIP) {
			return net.ParseIP(address).To4(), nil
		}
		delete(used, address) // the container now wants a different address
	}

	var chosen net.IP
	if staticIP != "" {
		ip := net.ParseIP(staticIP).To4()
		if ip == nil {
			return nil, fmt.Errorf("static IP %q is not an IPv4 address", staticIP)
		}
		if holder, taken := used[ip.String()]; taken {
			return nil, fmt.Errorf("static IP %s on network %s is already used by container %s", ip, spec.Name, holder)
		}
		chosen = ip
	} else {
		ip, err := nextFreeAddress(spec, used, a.data.Last[spec.Name])
		if err != nil {
			return nil, err
		}
		chosen = ip
		a.data.Last[spec.Name] = ip.String()
	}
	used[chosen.String()] = id
	a.data.Networks[spec.Name] = used
	if err := a.saveLocked(); err != nil {
		delete(used, chosen.String())
		return nil, err
	}
	return chosen, nil
}

// nextFreeAddress searches the pool for a free address, starting right after
// last and wrapping around. The gateway is never handed out.
func nextFreeAddress(spec NetworkSpec, used map[string]string, last string) (net.IP, error) {
	start, end := ipToUint32(net.ParseIP(spec.RangeStart)), ipToUint32(net.ParseIP(spec.RangeEnd))
	if start == 0 || end < start {
		return nil, fmt.Errorf("network %s has an invalid IP pool", spec.Name)
	}
	size := end - start + 1
	// Begin after the last address handed out, if it is still in the pool.
	first := start
	if previous := ipToUint32(net.ParseIP(last)); previous >= start && previous < end {
		first = previous + 1
	}
	gateway := ipToUint32(net.ParseIP(spec.Gateway))
	for step := uint32(0); step < size; step++ {
		candidate := start + (first-start+step)%size
		if candidate == gateway {
			continue
		}
		if _, taken := used[uint32ToIP(candidate).String()]; !taken {
			return uint32ToIP(candidate), nil
		}
	}
	return nil, fmt.Errorf("the IP pool %s-%s of network %s is full; enlarge the pool or delete unused containers", spec.RangeStart, spec.RangeEnd, spec.Name)
}

// Reserve records an address that a container already holds (for example one
// attached by an older VeloOS version). Conflicts are reported, not changed.
func (a *ipAllocator) Reserve(network, id, address string) error {
	ip := net.ParseIP(address).To4()
	if ip == nil {
		return fmt.Errorf("address %q is not IPv4", address)
	}
	a.mutex.Lock()
	defer a.mutex.Unlock()
	used := a.data.Networks[network]
	if used == nil {
		used = map[string]string{}
		a.data.Networks[network] = used
	}
	if holder, taken := used[ip.String()]; taken {
		if holder == id {
			return nil
		}
		return fmt.Errorf("address %s on network %s is held by both %s and %s", ip, network, holder, id)
	}
	used[ip.String()] = id
	return a.saveLocked()
}

// Release gives back every address container id holds on network.
func (a *ipAllocator) Release(network, id string) error {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	changed := false
	for address, holder := range a.data.Networks[network] {
		if holder == id {
			delete(a.data.Networks[network], address)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return a.saveLocked()
}

// ForgetNetwork drops every record of a deleted network.
func (a *ipAllocator) ForgetNetwork(network string) error {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	delete(a.data.Networks, network)
	delete(a.data.Last, network)
	return a.saveLocked()
}

// saveLocked writes the records atomically (temporary file, then rename).
// The caller holds a.mutex.
func (a *ipAllocator) saveLocked() error {
	if a.path == "" {
		return nil
	}
	content, err := json.Marshal(a.data)
	if err != nil {
		return fmt.Errorf("encode IP address records: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(a.path), 0o700); err != nil {
		return fmt.Errorf("save IP address records: %w", err)
	}
	temporary := a.path + ".tmp"
	if err := os.WriteFile(temporary, content, 0o600); err != nil {
		return fmt.Errorf("save IP address records: %w", err)
	}
	if err := os.Rename(temporary, a.path); err != nil {
		return fmt.Errorf("save IP address records: %w", err)
	}
	return nil
}
