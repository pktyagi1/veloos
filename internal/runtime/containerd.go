// Package runtime is the only part of VeloOS that talks to containerd.
//
// What is containerd?
//
//	containerd is the background service (daemon) that actually runs containers
//	on Linux. Docker and Kubernetes both use it under the hood. We talk to it
//	over a Unix socket (a special file, usually /run/containerd/containerd.sock)
//	using its official Go client library.
//
// Why keep it in its own package?
//
//	The rest of VeloOS (for example the HTTP API) uses the Engine contract in
//	engine.go, not the containerd client. Tests can supply a fake Engine without
//	root or containerd. This boundary isolates the single-host implementation;
//	it is not a multi-host scheduler or distributed state model.
//
// Files in this package:
//
//	engine.go      - runtime contracts and startup configuration
//	containerd.go  - client wiring, shared state and synchronization (this file)
//	containers.go  - container records, ownership checks and create/delete
//	container_tasks.go - task start/stop and process cleanup
//	container_spec.go  - OCI configuration, mounts and generated files
//	container_network.go - network claims, detach and release
//	container_logs.go - log access
//	request.go     - what a user may ask for (CreateRequest, Settings) and validation
//	networks.go    - network definitions (virtual switches) and validation
//	network.go     - the Network interface and the firewall plan
//	netnative.go   - attaching containers: bridges, veth pairs, macvlan/ipvlan, VLANs
//	firewall.go    - VeloOS's nftables table (NAT, published ports, isolation)
//	ipam.go        - handing out container IP addresses
//	netcompat.go   - getting along with Docker, ufw and firewalld
//	network_manager.go - creating, editing and deleting networks
//	supervisor.go  - restart policies
//	dns.go         - namespace-local DNS and network-scoped discovery
//	storage.go     - managed-volume lifecycle
//	storage_types.go, storage_state.go, storage_mounts.go, storage_engine.go
//	               - storage contracts, recovery, filesystems and engine methods
//
// Two words you will see a lot:
//   - Container: the saved definition (image, command, limits). It does nothing by itself.
//   - Task:      a running (or exited) process created from a container.
//     "Start" creates a task; "Stop" ends it; a container can exist with no task.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/client"
)

const (
	// Namespace is the containerd namespace VeloOS works in. containerd keeps
	// each namespace separate, so containers created by other tools (Docker uses
	// "moby", Kubernetes uses "k8s.io") are invisible to us and we cannot break them.
	Namespace = "veloos"

	// maxLogBytes caps how much log text one API call returns (64 KiB), so a
	// noisy container cannot produce a huge HTTP response.
	maxLogBytes = 64 * 1024

	// How long Stop waits after a polite SIGTERM before forcing SIGKILL.
	stopGracePeriod = 10 * time.Second

	// cpuPeriod is the length of one CPU accounting window in microseconds
	// (100 ms). A limit of 0.5 CPUs allows 50 ms of CPU time per window.
	cpuPeriod = 100_000

	// cleanupTimeout limits cleanup work that runs on a fresh context.
	cleanupTimeout = 10 * time.Second
)

// Containerd is the real Engine, backed by a containerd client connection.
type Containerd struct {
	client         *client.Client // connection to the containerd daemon
	logDirectory   string
	logMaxBytes    int64
	logFiles       int
	logLock        sync.RWMutex // serializes rotation with reads, start and delete
	stateDirectory string
	netnsDirectory string
	network        Network
	dns            *dnsService
	volumes        *volumeManager

	// networkFile and networks hold the network definitions. netLock guards
	// networks: mutations hold it for writing (together with mutation), and
	// readers such as List take it for reading.
	networkFile string
	netLock     sync.RWMutex
	networks    []NetworkSpec

	// mutation is a lock held by every operation that CHANGES something
	// (create, start, stop, delete, and the supervisor). It makes those
	// operations run one at a time, so two clicks on "Start" and "Stop" cannot
	// interfere with each other. Read-only operations (List, Logs) skip mutation
	// but can still acquire resource-specific locks such as netLock or logLock.
	mutation sync.Mutex

	// restartStates is the supervisor's memory (see supervisor.go). It has its
	// own small lock because List reads it without holding mutation.
	stateLock     sync.Mutex
	restartStates map[string]*restartState
	// operations maps a container name to the change in progress, e.g.
	// "stopping". Guarded by stateLock too (see operations.go).
	operations map[string]string
	// lastRepairError is the last firewall repair problem the supervisor
	// logged ("" = none), so each problem is logged once. Guarded by mutation.
	lastRepairError string
	lastDNSError    string
	// selinuxLabelsReserved is initialized lazily after containerd becomes
	// available, before the first operation can allocate a new MCS label.
	selinuxLabelsReserved bool
}

// New connects to containerd at the configured socket. Every call made through
// this client automatically uses the "veloos" namespace.
func New(config Config) (*Containerd, error) {
	if config.LogMaxBytes == 0 {
		config.LogMaxBytes = DefaultLogMaxBytes
	}
	if config.LogFiles == 0 {
		config.LogFiles = DefaultLogFiles
	}
	if config.LogMaxBytes < 0 || config.LogFiles < 2 || config.LogFiles > MaxLogFiles {
		return nil, fmt.Errorf("log size must be positive and log files must be between 2 and %d", MaxLogFiles)
	}
	connection, err := client.New(config.Socket, client.WithDefaultNamespace(Namespace))
	if err != nil {
		// %w "wraps" the original error, so callers can still inspect it.
		return nil, fmt.Errorf("configure containerd client: %w", err)
	}
	network := config.Network
	if network == nil {
		network = UnavailableNetwork{Reason: fmt.Errorf("no network was configured")}
	}
	netnsDirectory := config.NetnsDirectory
	if netnsDirectory == "" {
		netnsDirectory = DefaultNetnsDirectory
	}
	networks, err := initialNetworks(config.NetworkFile, config.DefaultSubnet)
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	volumeDirectory := config.VolumeDirectory
	if volumeDirectory == "" {
		volumeDirectory = filepath.Join(config.StateDirectory, "volumes")
	}
	volumes, err := newVolumeManager(volumeDirectory)
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	engine := &Containerd{
		client:         connection,
		logDirectory:   config.LogDirectory,
		logMaxBytes:    config.LogMaxBytes,
		logFiles:       config.LogFiles,
		stateDirectory: config.StateDirectory,
		netnsDirectory: netnsDirectory,
		network:        network,
		dns:            newDNSService(),
		volumes:        volumes,
		networkFile:    config.NetworkFile,
		networks:       networks,
		restartStates:  map[string]*restartState{},
		operations:     map[string]string{},
	}
	return engine, nil
}

// Close releases the connection to containerd. It does not stop any containers.
func (c *Containerd) Close() error {
	var dnsErr error
	if c.dns != nil {
		dnsErr = c.dns.close()
	}
	return errors.Join(dnsErr, c.client.Close())
}

// Version asks containerd for its version. The console uses it as a simple
// "is containerd reachable?" health check.
func (c *Containerd) Version(ctx context.Context) (string, error) {
	version, err := c.client.Version(ctx)
	if err != nil {
		return "", fmt.Errorf("containerd unavailable; check installation, socket and permissions: %w", err)
	}
	return version.Version, nil
}
