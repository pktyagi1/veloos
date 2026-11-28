// Package host reads basic health information about the Linux machine
// (memory, uptime, load) without needing root privileges.
//
// Linux publishes this information as plain-text "files" under /proc. They are
// not real files on disk; the kernel generates their content when they are read.
// For example:
//
//	/proc/meminfo  -> "MemTotal:  16314960 kB" and many similar lines
//	/proc/uptime   -> "35123.45 120000.00"   (seconds since boot, idle seconds)
//	/proc/loadavg  -> "0.52 0.58 0.59 1/987 12345"
package host

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Metrics is a snapshot of the host at one moment.
// Memory is kept in bytes (whole numbers); the web UI decides how to display it
// (MiB, GiB, ...). Keeping raw values here makes the API reusable by other clients.
type Metrics struct {
	Hostname        string    `json:"hostname"`
	Timestamp       time.Time `json:"timestamp"`
	MemoryTotal     uint64    `json:"memory_total_bytes"`
	MemoryAvailable uint64    `json:"memory_available_bytes"`
	UptimeSeconds   float64   `json:"uptime_seconds"`
	// LoadAverage holds the 1, 5 and 15 minute averages of runnable processes.
	// Note: this is NOT a CPU percentage.
	LoadAverage []float64 `json:"load_average"`
}

// Collector is anything that can produce Metrics.
// The API depends on this interface instead of LinuxCollector directly, so tests
// can supply fixed, predictable numbers. Later, a cluster version could collect
// metrics from remote hosts through the same interface.
type Collector interface {
	Collect() (Metrics, error)
}

// LinuxCollector reads Metrics from the /proc filesystem.
// Root is normally "/proc". Tests point it at a folder of sample files instead,
// so the parsing code can be tested on any machine.
type LinuxCollector struct {
	Root string
}

// Collect reads all metrics. It fails as a whole if any value is missing or
// invalid, rather than returning a misleading partial result.
func (c LinuxCollector) Collect() (Metrics, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return Metrics{}, fmt.Errorf("read hostname: %w", err)
	}

	file, err := os.Open(c.Root + "/meminfo")
	if err != nil {
		return Metrics{}, fmt.Errorf("open memory statistics: %w", err)
	}
	total, available, readErr := parseMemory(file)
	// Close the file before checking readErr so it is closed on every path.
	closeErr := file.Close()
	if readErr != nil {
		return Metrics{}, readErr
	}
	if closeErr != nil {
		return Metrics{}, fmt.Errorf("close memory statistics: %w", closeErr)
	}

	uptime, err := readNumbers(c.Root+"/uptime", 1) // only the first number is needed
	if err != nil {
		return Metrics{}, err
	}
	load, err := readNumbers(c.Root+"/loadavg", 3) // the three load averages
	if err != nil {
		return Metrics{}, err
	}
	return Metrics{
		Hostname: hostname, Timestamp: time.Now().UTC(),
		MemoryTotal: total, MemoryAvailable: available,
		UptimeSeconds: uptime[0], LoadAverage: load,
	}, nil
}

// parseMemory extracts MemTotal and MemAvailable (in bytes) from /proc/meminfo.
//
// Why MemAvailable and not MemFree? Linux uses spare RAM as a file cache, which
// it gives back instantly when programs need it. MemFree ignores that, so the
// machine would look almost full. MemAvailable is the kernel's estimate of what
// can really be used, which is what users expect to see.
//
// It accepts an io.Reader (not a file name) so tests can pass a plain string.
func parseMemory(reader io.Reader) (uint64, uint64, error) {
	values := make(map[string]uint64, 2)
	scanner := bufio.NewScanner(reader) // reads the input one line at a time
	for scanner.Scan() {
		// "MemTotal:  16314960 kB" -> ["MemTotal:", "16314960", "kB"]
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		if key != "MemTotal" && key != "MemAvailable" {
			continue // ignore every other line
		}
		if len(fields) != 3 || fields[2] != "kB" {
			return 0, 0, fmt.Errorf("invalid memory statistic %q", key)
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		// ^uint64(0) is the largest uint64. Checking against max/1024 makes sure
		// the multiplication below cannot overflow.
		if err != nil || value > ^uint64(0)/1024 {
			return 0, 0, fmt.Errorf("invalid memory value for %q", key)
		}
		values[key] = value * 1024 // the kernel's "kB" means KiB (1024 bytes)
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, fmt.Errorf("read memory statistics: %w", err)
	}
	total, hasTotal := values["MemTotal"]
	available, hasAvailable := values["MemAvailable"]
	// Sanity checks: both present, total not zero, and available not larger than total.
	if !hasTotal || !hasAvailable || total == 0 || available > total {
		return 0, 0, fmt.Errorf("missing or inconsistent memory statistics")
	}
	return total, available, nil
}

// readNumbers reads the first `count` space-separated numbers from a file.
// It is reused for both /proc/uptime and /proc/loadavg.
func readNumbers(path string, count int) ([]float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) < count {
		return nil, fmt.Errorf("missing values in %s", path)
	}
	values := make([]float64, count)
	for i := range values {
		values[i], err = strconv.ParseFloat(fields[i], 64)
		// Reject negative, NaN ("not a number") and infinite values: none of them
		// can be valid here, and NaN/Inf cannot even be encoded as JSON.
		if err != nil || values[i] < 0 || math.IsNaN(values[i]) || math.IsInf(values[i], 0) {
			return nil, fmt.Errorf("invalid value in %s", path)
		}
	}
	return values, nil
}
