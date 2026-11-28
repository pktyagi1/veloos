// This file defines the single-host runtime contracts and startup configuration.
package runtime

import (
	"context"
	"io"
)

// Container is the summary of one container that we send to the web console.
// The `json:"..."` tags set the field names used in the JSON response.
type Container struct {
	ID             string  `json:"id"`                        // the name chosen by the user
	Image          string  `json:"image"`                     // e.g. docker.io/library/busybox:1.37
	ImageReference string  `json:"image_reference,omitempty"` // exact reference supplied when the container was created
	App            string  `json:"app,omitempty"`             // VeloOS App manifest that owns this service, if any
	Status         string  `json:"status"`                    // created, running, stopped, ...
	PID            uint32  `json:"pid"`                       // Linux process ID of the task, 0 if not running
	ExitCode       *uint32 `json:"exit_code,omitempty"`       // set when the task has exited; a pointer so 0 is not hidden
	IP             string  `json:"ip,omitempty"`              // address on its network while running
	Restarts       int     `json:"restarts"`                  // automatic restarts since velod started
	Desired        string  `json:"desired"`                   // what the user asked for: "running" or "stopped"
	// Operation is the change in progress right now, e.g. "stopping" (see
	// operations.go). Every browser sees it, so a slow stop shows as
	// "Stopping..." everywhere instead of looking like nothing happened.
	Operation string `json:"operation,omitempty"`
	Settings         // restart policy, network, ports and limits
}

// StopOptions changes how Stop ends a container. A struct (instead of a bool
// parameter) leaves room for more options later, such as a custom timeout.
type StopOptions struct {
	// Force skips the polite SIGTERM and kills at once with SIGKILL, like
	// "Power off" for a VM. Without it Stop is a graceful "Shut down".
	Force bool `json:"force"`
}

// ContainerManager is the container capability of an Engine. Every method takes
// a context so the caller can cancel or time-limit an operation.
type ContainerManager interface {
	List(context.Context) ([]Container, error)
	Create(context.Context, CreateRequest) error
	Start(context.Context, string) error
	Stop(ctx context.Context, id string, options StopOptions) error
	Restart(context.Context, string) error
	Delete(context.Context, string) error
	Logs(context.Context, string) (string, error)
	LogsFrom(context.Context, string, int64, string) (LogChunk, error)
	Exec(context.Context, string, []string) (ExecResult, error)
	// ExecTerminal starts an audited interactive PTY session on the container.
	ExecTerminal(context.Context, string, []string, string, io.Reader, io.Writer, TerminalSize, <-chan TerminalSize) (uint32, error)
	// Inspect and Update power the container's detail page and its
	// "Edit settings" dialog (see container_ops.go).
	Inspect(context.Context, string) (ContainerDetails, error)
	Update(ctx context.Context, id string, request UpdateRequest) (UpdateResult, error)
}

// TerminalSize is a terminal's visible column and row count.
type TerminalSize struct {
	Width  uint32
	Height uint32
}

// Engine combines the capabilities used by the HTTP API. Containerd implements
// them in production; tests can supply a fake without root or containerd.
// Embedding interfaces preserves their methods without duplicating contracts.
type Engine interface {
	Version(context.Context) (string, error)
	ContainerManager
	NetworkManager
	StorageManager
	ImageManager
}

// Config holds everything New needs. Using a struct instead of many function
// parameters means new options can be added without breaking callers.
type Config struct {
	Socket         string  // containerd socket, e.g. /run/containerd/containerd.sock
	LogDirectory   string  // folder for each container's log file
	LogMaxBytes    int64   // rotation target per file; zero uses DefaultLogMaxBytes
	LogFiles       int     // active file plus archives (2-10); zero uses DefaultLogFiles
	StateDirectory string  // folder for generated per-container files (resolv.conf, hosts)
	Network        Network // container networking; nil means "not available"
	// NetworkFile is where network definitions are saved (networks.json).
	// Empty keeps them in memory only, which tests use.
	NetworkFile string
	// DefaultSubnet is the default network's subnet when NetworkFile does not
	// exist yet. Empty means DefaultSubnet (10.42.0.0/24).
	DefaultSubnet string
	// NetnsDirectory is where each running container's network
	// namespace is "pinned" (see startTask). Empty means DefaultNetnsDirectory.
	NetnsDirectory string
	// VolumeDirectory stores managed volume images and their definitions.
	// Empty creates a private "volumes" directory under StateDirectory.
	VolumeDirectory string
}

// DefaultNetnsDirectory lives on /run (memory), because network namespaces
// never survive a reboot anyway.
const DefaultNetnsDirectory = "/run/veloos/netns"
