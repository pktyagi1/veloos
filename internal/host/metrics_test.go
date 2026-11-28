// Tests for /proc parsing. They use sample text and a temporary folder instead
// of the real /proc, so results are the same on every machine.
package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMemoryParsing feeds valid and broken meminfo text to parseMemory and
// checks that only consistent values are accepted.
func TestMemoryParsing(t *testing.T) {
	total, available, err := parseMemory(strings.NewReader("MemTotal: 1000 kB\nMemFree: 10 kB\nMemAvailable: 400 kB\n"))
	if err != nil || total != 1024000 || available != 409600 {
		t.Fatalf("got total=%d available=%d error=%v", total, available, err)
	}
	for name, input := range map[string]string{
		"missing":      "MemTotal: 10 kB\n",
		"bad number":   "MemTotal: nope kB\nMemAvailable: 2 kB\n",
		"bad unit":     "MemTotal: 10 bytes\nMemAvailable: 2 kB\n",
		"inconsistent": "MemTotal: 10 kB\nMemAvailable: 20 kB\n",
		"overflow":     "MemTotal: 18446744073709551615 kB\nMemAvailable: 2 kB\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parseMemory(strings.NewReader(input)); err == nil {
				t.Fatal("invalid data accepted")
			}
		})
	}
}

// TestLinuxCollector points LinuxCollector.Root at fake /proc files and checks
// the complete Metrics result.
func TestLinuxCollector(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{
		"meminfo": "MemTotal: 1000 kB\nMemAvailable: 400 kB\n",
		"uptime":  "1234.5 4567\n",
		"loadavg": "0.5 0.6 0.7 1/100 22\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	metrics, err := (LinuxCollector{Root: root}).Collect()
	if err != nil || metrics.UptimeSeconds != 1234.5 || len(metrics.LoadAverage) != 3 || metrics.Hostname == "" {
		t.Fatalf("metrics=%+v error=%v", metrics, err)
	}
	if err := os.WriteFile(filepath.Join(root, "loadavg"), []byte("NaN 1 2"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := (LinuxCollector{Root: root}).Collect(); err == nil {
		t.Fatal("non-finite metrics accepted")
	}
	if _, err := (LinuxCollector{Root: filepath.Join(root, "missing")}).Collect(); err == nil {
		t.Fatal("missing metrics returned success")
	}
}
