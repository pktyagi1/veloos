// This file parses CLI port/mount settings and reads bounded configuration input.
package cli

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/pktyagi1/veloos/internal/runtime"
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ", ") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func parsePort(value string) (runtime.PortMapping, error) {
	var result runtime.PortMapping
	ports, protocol, explicit := strings.Cut(value, "/")
	if !explicit {
		protocol = "tcp"
	}
	if protocol != "tcp" && protocol != "udp" {
		return result, fmt.Errorf("invalid --publish protocol in %q", value)
	}
	parts := strings.Split(ports, ":")
	if len(parts) == 3 {
		ip := net.ParseIP(parts[0])
		if ip == nil || ip.To4() == nil {
			return result, fmt.Errorf("invalid host IPv4 in --publish %q", value)
		}
		result.HostIP, parts = parts[0], parts[1:]
	}
	if len(parts) != 2 {
		return result, fmt.Errorf("--publish %q requires [IPv4:]HOST:CONTAINER[/tcp|udp]", value)
	}
	host, err1 := strconv.ParseUint(parts[0], 10, 16)
	container, err2 := strconv.ParseUint(parts[1], 10, 16)
	if err1 != nil || err2 != nil || host == 0 || container == 0 {
		return result, fmt.Errorf("ports must be between 1 and 65535 in %q", value)
	}
	result.HostPort, result.ContainerPort, result.Protocol = uint16(host), uint16(container), protocol
	return result, nil
}

func parseMount(value string) (runtime.VolumeMount, error) {
	var result runtime.VolumeMount
	reader := csv.NewReader(strings.NewReader(value))
	fields, err := reader.Read()
	if err != nil {
		return result, fmt.Errorf("invalid --mount: %w", err)
	}
	if _, err := reader.Read(); err != io.EOF {
		return result, errors.New("--mount must contain a single CSV record")
	}
	input := make(map[string]any)
	for _, field := range fields {
		key, value, ok := strings.Cut(field, "=")
		if _, exists := input[key]; exists {
			return result, fmt.Errorf("duplicate --mount key %q", key)
		}
		if !ok {
			return result, fmt.Errorf("--mount fields require key=value")
		}
		switch key {
		case "type", "source", "target":
			input[key] = value
		case "read_only":
			if value != "true" && value != "false" {
				return result, errors.New("--mount read_only must be true or false")
			}
			input[key] = value == "true"
		case "selinux":
			if value != runtime.SELinuxPrivate && value != runtime.SELinuxShared {
				return result, fmt.Errorf("--mount selinux must be %q or %q", runtime.SELinuxPrivate, runtime.SELinuxShared)
			}
			input[key] = value
		default:
			return result, fmt.Errorf("unknown --mount key %q", key)
		}
	}
	data, err := json.Marshal(input)
	if err != nil {
		return result, err
	}
	// Reuse the API model's defaults: host folders read-only, volumes writable.
	err = json.Unmarshal(data, &result)
	return result, err
}

func (c *command) readFile(path string, value any) error {
	if path == "" {
		return errors.New("-f FILE is required; use - for standard input")
	}
	reader := c.in
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open input: %w", err)
		}
		defer file.Close()
		reader = file
	}
	data, err := io.ReadAll(io.LimitReader(reader, 32*1024+1))
	if err != nil {
		return fmt.Errorf("read input: %w", err)
	}
	if len(data) > 32*1024 {
		return errors.New("input exceeds the API's 32 KiB limit")
	}
	if !strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
		return errors.New("input must be one JSON object")
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("invalid configuration JSON: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("input must contain exactly one JSON object")
	}
	return nil
}
