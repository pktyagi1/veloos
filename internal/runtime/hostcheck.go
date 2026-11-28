// This file implements `velod check`: a quick report on whether this Linux host
// has everything VeloOS needs. Distributions differ (other firewalls such as
// ufw or firewalld, cgroup v1 or v2, SELinux, ...), so instead of
// failing later with a confusing error, users can run one command and see what
// to fix. Checks only READ the system; they never change it.
package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Check results.
const (
	CheckOK   = "ok"   // everything is fine
	CheckWarn = "warn" // works, but something deserves attention
	CheckFail = "fail" // a feature will not work until this is fixed
)

// CheckResult is one line of the report.
type CheckResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // CheckOK, CheckWarn or CheckFail
	Detail string `json:"detail"`
}

// HostCheckConfig says where to look. Root is "/" on a real host; tests point
// it at a temporary folder that imitates a host.
type HostCheckConfig struct {
	Root             string
	ContainerdSocket string
	// lookPath finds programs such as nft; nil means exec.LookPath.
	lookPath func(string) (string, error)
}

// CheckHost runs every check and returns the results in a fixed order.
func CheckHost(config HostCheckConfig) []CheckResult {
	if config.Root == "" {
		config.Root = "/"
	}
	if config.lookPath == nil {
		config.lookPath = exec.LookPath
	}
	// path turns an absolute host path into one below Root.
	path := func(name string) string { return filepath.Join(config.Root, name) }
	var results []CheckResult
	add := func(name, status, detail string) {
		results = append(results, CheckResult{Name: name, Status: status, Detail: detail})
	}

	// 1. Root privileges: containerd's socket and network changes need root.
	if os.Geteuid() == 0 {
		add("privileges", CheckOK, "running as root")
	} else {
		add("privileges", CheckWarn, "not running as root; velod itself must run as root (e.g. with sudo or as a systemd service)")
	}

	// 2. containerd.
	if info, err := os.Stat(path(config.ContainerdSocket)); err == nil && info.Mode()&os.ModeSocket != 0 {
		add("containerd", CheckOK, "socket found at "+config.ContainerdSocket)
	} else {
		add("containerd", CheckFail, "no socket at "+config.ContainerdSocket+"; install containerd 2.x and start it (systemctl enable --now containerd)")
	}

	// 3. nftables in the kernel. VeloOS writes its firewall rules over
	// netlink itself, so no nft or iptables program is needed for that.
	if _, err := os.Stat(path("/sys/module/nf_tables")); err == nil {
		add("nftables", CheckOK, "nf_tables kernel module loaded; VeloOS keeps its rules in table ip veloos")
	} else {
		add("nftables", CheckWarn, "nf_tables kernel module not loaded yet (normally loaded automatically; if networks fail, try: sudo modprobe nf_tables)")
	}

	// 4. Other firewalls. A "drop" in their rules cannot be overridden by
	// VeloOS's table, so velod asks them to let its bridges through (see
	// netcompat.go). That step needs their own tools.
	_, iptablesErr := config.lookPath("iptables")
	dockerPresent := false
	for _, socket := range []string{"/run/docker.sock", "/var/run/docker.sock"} {
		if _, err := os.Stat(path(socket)); err == nil {
			dockerPresent = true
		}
	}
	ufwEnabled := false
	if data, err := os.ReadFile(path("/etc/ufw/ufw.conf")); err == nil && strings.Contains(string(data), "ENABLED=yes") {
		ufwEnabled = true
	}
	for _, firewall := range []struct {
		name    string
		present bool
	}{{"docker", dockerPresent}, {"ufw", ufwEnabled}} {
		switch {
		case !firewall.present:
		case iptablesErr != nil:
			add(firewall.name, CheckFail, firewall.name+" blocks forwarded traffic by default and the iptables tool is missing, so velod cannot allow its bridges; NAT containers will have no internet access")
		default:
			add(firewall.name, CheckOK, firewall.name+" detected; velod adds two ACCEPT rules for velo* bridges to the iptables FORWARD chain (isolation still applies)")
		}
	}
	if _, err := os.Stat(path("/run/firewalld")); err == nil {
		if _, err := config.lookPath("firewall-cmd"); err != nil {
			add("firewalld", CheckFail, "firewalld is present but firewall-cmd is missing, so velod cannot add its bridges to the trusted zone")
		} else {
			add("firewalld", CheckOK, "firewalld detected; velod adds its bridges to the trusted zone (runtime only, repeated after reloads)")
		}
	}
	if ufwEnabled {
		add("published ports", CheckWarn, "ports published by containers are reachable even if ufw would block them (as with Docker); publish only what should be public")
	}

	// 5. IPv4 forwarding. velod turns it on when it creates a NAT network.
	if data, err := os.ReadFile(path("/proc/sys/net/ipv4/ip_forward")); err == nil && strings.TrimSpace(string(data)) != "1" {
		add("ip forwarding", CheckWarn, "net.ipv4.ip_forward is off now; velod turns it on when a NAT network is used")
	}

	// 6. cgroups: limits (memory, CPU, processes) are enforced through them.
	if _, err := os.Stat(path("/sys/fs/cgroup/cgroup.controllers")); err == nil {
		add("cgroups", CheckOK, "cgroup v2 (unified)")
	} else {
		add("cgroups", CheckWarn, "cgroup v1 detected; containerd supports it, but cgroup v2 is recommended (systemd.unified_cgroup_hierarchy=1)")
	}

	// 7. Managed storage needs filesystem utilities and loop devices. This is
	// a warning, not a failure: host-folder mappings can still be used.
	var missingStorage []string
	for _, tool := range []string{"mkfs.ext4", "resize2fs", "mount", "umount"} {
		if _, err := config.lookPath(tool); err != nil {
			missingStorage = append(missingStorage, tool)
		}
	}
	if _, err := os.Stat(path("/dev/loop-control")); err != nil {
		missingStorage = append(missingStorage, "/dev/loop-control")
	}
	if len(missingStorage) == 0 && os.Geteuid() == 0 {
		add("managed volumes", CheckOK, "ext4 tools and loop devices are available")
	} else if len(missingStorage) == 0 {
		add("managed volumes", CheckWarn, "run velod as root to create and mount managed volumes")
	} else {
		add("managed volumes", CheckWarn, "managed volumes need root, ext4 tools and loop devices; missing: "+strings.Join(missingStorage, ", ")+" (host-folder mappings remain available)")
	}

	// 8. Kernel features. Modules are usually loaded automatically on first
	// use, so "not loaded" is only informational. A module that is neither
	// built in nor installed for the running kernel cannot be loaded at all
	// (openSUSE's minimal kernel-default-base, for example, omits ipvlan).
	installed, release, indexed := kernelModuleIndex(path)
	var missing, unavailable []string
	coreUnavailable := false
	for _, module := range []string{"bridge", "macvlan", "ipvlan", "8021q", "veth", "nf_nat"} {
		if _, err := os.Stat(path("/sys/module/" + module)); err == nil {
			continue
		}
		switch {
		case !indexed:
			missing = append(missing, module)
		case installed[module] == moduleBuiltin:
		case installed[module] == moduleLoadable:
			missing = append(missing, module)
		default:
			unavailable = append(unavailable, module)
			// NAT networks, including the default one, need these.
			coreUnavailable = coreUnavailable || module == "bridge" || module == "veth" || module == "nf_nat"
		}
	}
	switch {
	case len(unavailable) > 0:
		status := CheckWarn
		if coreUnavailable {
			status = CheckFail
		}
		detail := "not available in kernel " + release + ": " + strings.Join(unavailable, ", ") +
			" (networks that need them will fail; install the distribution's full kernel modules package, e.g. kernel-default instead of kernel-default-base on openSUSE)"
		if len(missing) > 0 {
			detail += "; not loaded yet: " + strings.Join(missing, ", ")
		}
		add("kernel modules", status, detail)
	case len(missing) > 0:
		add("kernel modules", CheckWarn, "not loaded yet: "+strings.Join(missing, ", ")+" (normally loaded automatically; if a network fails, try: sudo modprobe <name>)")
	default:
		add("kernel modules", CheckOK, "bridge, macvlan, ipvlan, 8021q, veth and nf_nat are available")
	}

	// 9. SELinux storage mappings require an explicit relabel policy.
	if data, err := os.ReadFile(path("/sys/fs/selinux/enforce")); err == nil && strings.TrimSpace(string(data)) == "1" {
		add("selinux", CheckWarn, "SELinux is enforcing; VeloOS needs the distribution's container SELinux policy to assign workload labels (container-selinux on RHEL-family systems); every storage mapping needs an explicit private/shared policy; relabeling changes host file labels recursively and persists; verify AVCs with ausearch -m avc")
	}
	return results
}

const (
	moduleBuiltin  = "builtin"
	moduleLoadable = "loadable"
)

// kernelModuleIndex reads modules.builtin and modules.dep for the running
// kernel and maps module names to moduleBuiltin or moduleLoadable. indexed is
// false when the lists cannot be read, so callers must not guess.
func kernelModuleIndex(path func(string) string) (modules map[string]string, release string, indexed bool) {
	data, err := os.ReadFile(path("/proc/sys/kernel/osrelease"))
	if err != nil {
		return nil, "", false
	}
	release = strings.TrimSpace(string(data))
	if release == "" || strings.Contains(release, "/") {
		return nil, "", false
	}
	// Module file names may use "-" where module names use "_".
	name := func(line string) string {
		file, _, _ := strings.Cut(line, ":")
		base := filepath.Base(strings.TrimSpace(file))
		if i := strings.Index(base, ".ko"); i > 0 {
			return strings.ReplaceAll(base[:i], "-", "_")
		}
		return ""
	}
	for _, dir := range []string{"/lib/modules/", "/usr/lib/modules/"} {
		builtin, builtinErr := os.ReadFile(path(dir + release + "/modules.builtin"))
		dep, depErr := os.ReadFile(path(dir + release + "/modules.dep"))
		if builtinErr != nil || depErr != nil {
			continue
		}
		modules = map[string]string{}
		for _, line := range strings.Split(string(dep), "\n") {
			if module := name(line); module != "" {
				modules[module] = moduleLoadable
			}
		}
		for _, line := range strings.Split(string(builtin), "\n") {
			if module := name(line); module != "" {
				modules[module] = moduleBuiltin
			}
		}
		return modules, release, true
	}
	return nil, release, false
}

// FormatCheckResults turns results into aligned text lines for the terminal.
func FormatCheckResults(results []CheckResult) string {
	var builder strings.Builder
	for _, result := range results {
		fmt.Fprintf(&builder, "[%-4s] %-31s %s\n", result.Status, result.Name, result.Detail)
	}
	return builder.String()
}
