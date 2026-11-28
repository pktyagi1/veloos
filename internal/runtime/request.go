// This file defines WHAT a user can ask for when creating a container, and the
// rules that decide whether a request is acceptable. Nothing here talks to
// containerd; it is plain data and validation, so it is easy to test and to
// reuse later (for example, a Compose parser will produce these same structs).
package runtime

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"regexp"
	"sort"
	"strings"
)

// Restart policies. The names match Docker and Compose, so Compose files can be
// mapped onto them directly later.
const (
	RestartNo            = "no"             // never restart automatically
	RestartOnFailure     = "on-failure"     // restart only when the process exits with a non-zero code
	RestartAlways        = "always"         // restart whenever the process exits; a manual stop lasts until velod restarts
	RestartUnlessStopped = "unless-stopped" // like "always", but a manual stop also survives velod restarts
)

// Network choices for a container. Besides "none", the value is the name of a
// network defined on the Networks page (see networks.go), e.g. "default".
const (
	NetworkNone = "none" // completely isolated: only a loopback interface
	// legacyBridgeNetwork is what containers created before named networks
	// existed have stored. It means the default network.
	legacyBridgeNetwork = "bridge"
)

// Limits and defaults for container settings.
const (
	defaultMemoryMiB = 128
	minMemoryMiB     = 16
	maxMemoryMiB     = 1024 * 1024 // 1 TiB, just a sanity cap
	defaultPidsLimit = 128
	minPidsLimit     = 16
	maxPidsLimit     = 65536
	minCPUs          = 0.01
	maxCPUs          = 1024
	maxEnvVars       = 128
	maxEnvKeyBytes   = 256
	maxEnvValueBytes = 4096
	maxPorts         = 32
	maxArgs          = 64
	maxArgBytes      = 4096
	maxImageBytes    = 512
)

// Container labels used by VeloOS. Labels are small key/value strings that
// containerd stores with each container, so VeloOS can remember settings across
// restarts without a separate database.
const (
	// ownerLabel is stamped on every container we create. Before changing any
	// container we check for this label, as a second safety net on top of the
	// namespace: VeloOS only ever touches containers it created itself.
	ownerLabel = "io.veloos.managed"
	// appLabel identifies containers created from a VeloOS App manifest.
	appLabel = "io.veloos.app"
	// imageReferenceLabel preserves the exact requested name alongside the
	// normalized containerd image name shown in the inventory.
	imageReferenceLabel = "io.veloos.image-reference"

	// settingsLabel stores the container's Settings as JSON. Environment
	// variables are deliberately NOT stored here because they may hold secrets.
	settingsLabel = "io.veloos.settings"

	// desiredLabel records what the user last asked for: "running" or "stopped".
	// The supervisor uses it to decide whether an exited container should be
	// restarted according to its restart policy.
	desiredLabel = "io.veloos.desired-state"

	// stoppedByUserLabel is "true" when the user pressed Stop, as opposed to
	// the container never being started or exiting under its restart policy.
	// It is the only difference between "always" and "unless-stopped": when
	// velod starts, it starts "always" containers that carry this label again
	// (see resumeOnStartup in supervisor.go). Start clears it.
	stoppedByUserLabel = "io.veloos.stopped-by-user"

	// ipLabel holds the container's current IP address on its network.
	ipLabel = "io.veloos.ip"
	// netnsLabel holds the path of the container's pinned network namespace
	// while it is attached to a network (see startTask).
	netnsLabel = "io.veloos.netns"
	// networkConfigLabel holds the exact network configuration used to attach
	// the container. Detach must use the same configuration, even if the
	// network definition has changed since. The key still says "cni" because
	// older versions used CNI plugins; keeping it lets velod clean up
	// containers they attached.
	networkConfigLabel = "io.veloos.cni-config"

	// deletingLabel is "true" once Delete starts removing a container. A
	// container still carrying it after a crash is deleted again on startup
	// (see deleteStopped).
	deletingLabel = "io.veloos.deleting"

	desiredRunning = "running"
	desiredStopped = "stopped"

	// containerd rejects label values longer than this.
	maxLabelBytes = 4096
)

// idPattern describes a valid container name: it starts with a lowercase letter,
// followed by up to 62 lowercase letters, digits or hyphens. Keeping names this
// simple means they are always safe to use inside file paths, URLs and hostnames.
var idPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// envKeyPattern describes a valid environment variable name, e.g. DATABASE_URL.
var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)

// PortMapping publishes one container port on the host, like "8080:80" in
// Docker. Traffic to HostIP:HostPort on the host is forwarded to ContainerPort
// inside the container.
type PortMapping struct {
	HostPort      uint16 `json:"host_port"`         // port on the host, 1-65535
	ContainerPort uint16 `json:"container_port"`    // port the app listens on inside the container
	Protocol      string `json:"protocol"`          // "tcp" (default) or "udp"
	HostIP        string `json:"host_ip,omitempty"` // host IPv4 address to listen on; empty = all addresses
}

// Settings are the container options that VeloOS manages and shows in the
// console. They are saved in the settingsLabel, so they survive velod restarts.
//
// The same struct is embedded in CreateRequest (input) and Container (output),
// so a field only needs to be added in one place.
type Settings struct {
	Restart   string        `json:"restart"`             // one of the Restart* constants; default "no"
	Network   string        `json:"network"`             // a network name (default: "default") or NetworkNone
	StaticIP  string        `json:"static_ip,omitempty"` // fixed IPv4 address; empty = automatic from the network's pool
	Ports     []PortMapping `json:"ports"`               // published ports; NAT networks only
	Mounts    []VolumeMount `json:"mounts"`              // persistent volumes or host folders attached to container paths
	MemoryMiB int           `json:"memory_mib"`          // RAM limit in MiB; default 128
	CPUs      float64       `json:"cpus"`                // CPU limit, e.g. 0.5 = half a core; 0 = no limit
	PidsLimit int           `json:"pids_limit"`          // maximum number of processes; default 128
}

// CreateRequest is what the user submits to create a container.
//
// It deliberately has no fields for host networking or "privileged" mode.
// Storage mappings do allow an administrator to expose a selected host folder;
// the UI warns about this, defaults those mappings to read-only, and protects
// system pseudo-filesystems. Per-resource RBAC is a future safeguard.
//
// Zero values mean "use the default", so `{"id":"web","image":"nginx"}` is a
// complete request.
type CreateRequest struct {
	ID    string            `json:"id"`            // container name, must match idPattern
	App   string            `json:"app,omitempty"` // optional VeloOS App owner
	Image string            `json:"image"`         // image reference to pull from a registry
	Args  []string          `json:"args"`          // optional command; empty means "use the image default"
	Env   map[string]string `json:"env"`           // extra environment variables, e.g. {"MODE": "debug"}

	// Settings is "embedded": its fields appear directly in the JSON object
	// (e.g. "restart", "ports") instead of under a nested "settings" key.
	Settings
}

// withDefaults returns a copy of the request with every empty setting replaced
// by its default. The original request is not modified.
func (request CreateRequest) withDefaults() CreateRequest {
	request.Settings = request.Settings.withDefaults(DefaultNetwork)
	return request
}

// withDefaults fills empty settings. defaultNetwork differs between new
// requests (the default network) and containers created before networking
// existed (none).
func (s Settings) withDefaults(defaultNetwork string) Settings {
	if s.Restart == "" {
		s.Restart = RestartNo
	}
	if s.Network == "" {
		s.Network = defaultNetwork
	}
	if s.Network == legacyBridgeNetwork {
		s.Network = DefaultNetwork
	}
	if s.MemoryMiB == 0 {
		s.MemoryMiB = defaultMemoryMiB
	}
	if s.PidsLimit == 0 {
		s.PidsLimit = defaultPidsLimit
	}
	// Copy the slice so editing the result never changes the caller's data.
	ports := make([]PortMapping, len(s.Ports))
	for index, port := range s.Ports {
		if port.Protocol == "" {
			port.Protocol = "tcp"
		}
		if port.HostIP == "0.0.0.0" {
			port.HostIP = "" // both spellings mean "all addresses"; keep one form
		}
		ports[index] = port
	}
	s.Ports = ports
	s.Mounts = append([]VolumeMount(nil), s.Mounts...)
	return s
}

// ValidateCreate checks a CreateRequest before any real work starts.
// It is exported (starts with a capital letter) so the HTTP layer can reuse the
// exact same rules and reject bad input early with a clear message.
func ValidateCreate(request CreateRequest) error {
	request = request.withDefaults()
	if !idPattern.MatchString(request.ID) {
		return fmt.Errorf("name must start with a lowercase letter and contain only lowercase letters, digits or hyphens (maximum 63 characters)")
	}
	if request.App != "" {
		service, belongs := strings.CutPrefix(request.ID, request.App+"-")
		if !idPattern.MatchString(request.App) || !belongs || !idPattern.MatchString(service) {
			return fmt.Errorf("app must be a valid name and container name must be APP-SERVICE")
		}
	}
	if len(request.Image) == 0 || len(request.Image) > maxImageBytes {
		return fmt.Errorf("image reference must contain between 1 and %d bytes", maxImageBytes)
	}
	// We do not parse the image name ourselves: containerd already does that when
	// pulling, and having two parsers could make them disagree.

	// Upper limits keep a single request from using excessive memory.
	if len(request.Args) > maxArgs {
		return fmt.Errorf("command may contain at most %d arguments", maxArgs)
	}
	for _, argument := range request.Args {
		if len(argument) > maxArgBytes {
			return fmt.Errorf("each command argument must contain at most %d bytes", maxArgBytes)
		}
	}
	if err := validateEnv(request.Env); err != nil {
		return err
	}
	return request.Settings.validate()
}

// validateEnv checks environment variable names and sizes.
func validateEnv(env map[string]string) error {
	if len(env) > maxEnvVars {
		return fmt.Errorf("at most %d environment variables are allowed", maxEnvVars)
	}
	for key, value := range env {
		if len(key) > maxEnvKeyBytes || !envKeyPattern.MatchString(key) {
			return fmt.Errorf("environment variable name %q must start with a letter or underscore and contain only letters, digits, underscores or dots", key)
		}
		if len(value) > maxEnvValueBytes {
			return fmt.Errorf("environment variable %s must be at most %d bytes", key, maxEnvValueBytes)
		}
		for _, character := range value {
			if character == 0 {
				return fmt.Errorf("environment variable %s must not contain a NUL character", key)
			}
		}
	}
	return nil
}

// validate checks settings that already have their defaults applied.
func (s Settings) validate() error {
	switch s.Restart {
	case RestartNo, RestartOnFailure, RestartAlways, RestartUnlessStopped:
	default:
		return fmt.Errorf("restart must be one of: no, on-failure, always, unless-stopped")
	}
	if s.Network != NetworkNone && (!networkNamePattern.MatchString(s.Network) || reservedNetworkNames[s.Network]) {
		return fmt.Errorf("network must be %q or the name of a network", NetworkNone)
	}
	// Whether the address fits the network's subnet is checked by the engine,
	// which knows the network definitions.
	if s.StaticIP != "" {
		if s.Network == NetworkNone {
			return fmt.Errorf("a static IP needs a network; it cannot be used with %q", NetworkNone)
		}
		if ip := net.ParseIP(s.StaticIP); ip == nil || ip.To4() == nil {
			return fmt.Errorf("static IP %q must be an IPv4 address", s.StaticIP)
		}
	}
	if s.MemoryMiB < minMemoryMiB || s.MemoryMiB > maxMemoryMiB {
		return fmt.Errorf("memory limit must be between %d and %d MiB", minMemoryMiB, maxMemoryMiB)
	}
	if s.PidsLimit < minPidsLimit || s.PidsLimit > maxPidsLimit {
		return fmt.Errorf("process limit must be between %d and %d", minPidsLimit, maxPidsLimit)
	}
	if err := validateMountDefinitions(s.Mounts); err != nil {
		return err
	}
	// math.IsNaN guards against values that are "not a number".
	if math.IsNaN(s.CPUs) || (s.CPUs != 0 && (s.CPUs < minCPUs || s.CPUs > maxCPUs)) {
		return fmt.Errorf("CPU limit must be 0 (no limit) or between %.2f and %d", minCPUs, maxCPUs)
	}
	return validatePorts(s.Network, s.Ports)
}

// validatePorts checks each published port and rejects duplicates.
func validatePorts(network string, ports []PortMapping) error {
	if len(ports) > 0 && network == NetworkNone {
		return fmt.Errorf("published ports need a NAT network; isolated containers cannot publish ports")
	}
	if len(ports) > maxPorts {
		return fmt.Errorf("at most %d published ports are allowed", maxPorts)
	}
	for index, port := range ports {
		if port.HostPort == 0 || port.ContainerPort == 0 {
			return fmt.Errorf("port numbers must be between 1 and 65535")
		}
		if port.Protocol != "tcp" && port.Protocol != "udp" {
			return fmt.Errorf("port protocol must be \"tcp\" or \"udp\"")
		}
		// Only IPv4 is supported in this version; To4() returns nil for IPv6.
		if port.HostIP != "" {
			if ip := net.ParseIP(port.HostIP); ip == nil || ip.To4() == nil {
				return fmt.Errorf("host IP %q must be an IPv4 address", port.HostIP)
			}
		}
		// Compare with the ports after this one, so each pair is checked once.
		for _, other := range ports[index+1:] {
			if portsOverlap(port, other) {
				return fmt.Errorf("host port %d/%s is listed more than once", port.HostPort, port.Protocol)
			}
		}
	}
	return nil
}

// portsOverlap reports whether two mappings would claim the same host port.
// An empty HostIP means "all addresses", so it overlaps with any specific IP.
func portsOverlap(a, b PortMapping) bool {
	return a.Protocol == b.Protocol && a.HostPort == b.HostPort &&
		(a.HostIP == "" || b.HostIP == "" || a.HostIP == b.HostIP)
}

// envList turns {"B":"2","A":"1"} into ["A=1","B=2"], the format Linux uses.
// Sorting makes the result the same every time, which helps tests and debugging.
func envList(env map[string]string) []string {
	result := make([]string, 0, len(env))
	for key, value := range env {
		result = append(result, key+"="+value)
	}
	sort.Strings(result)
	return result
}

// encodeSettings converts settings to the JSON text stored in settingsLabel.
func encodeSettings(settings Settings) (string, error) {
	data, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("encode container settings: %w", err)
	}
	if len(data) > maxLabelBytes {
		return "", fmt.Errorf("container settings are too large to store")
	}
	return string(data), nil
}

// decodeSettings reads settings back from a container's labels.
//
// Containers created before settings existed have no settingsLabel. They were
// always isolated, so they get the "none" network and the old fixed limits.
func decodeSettings(labels map[string]string) (Settings, error) {
	value, exists := labels[settingsLabel]
	if !exists {
		return Settings{}.withDefaults(NetworkNone), nil
	}
	var settings Settings
	if err := json.Unmarshal([]byte(value), &settings); err != nil {
		return Settings{}, fmt.Errorf("read container settings: %w", err)
	}
	return settings.withDefaults(NetworkNone), nil
}
