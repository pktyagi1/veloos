package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"
	"unicode"
)

func (c *command) writeJSON(value any) error {
	encoder := json.NewEncoder(c.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func (c *command) success(resource, action, name string) error {
	if c.output == "json" {
		return c.writeJSON(map[string]string{"status": "success", "resource": resource, "action": action, "name": name})
	}
	_, err := fmt.Fprintf(c.out, "%s %s: %s\n", resource, action, name)
	return err
}

func (c *command) read(ctx context.Context, path, key string) error {
	var result json.RawMessage
	if _, err := c.client.request(ctx, "GET", path, nil, &result); err != nil {
		return err
	}
	if key == "" || c.output == "json" {
		return c.writeJSON(result)
	}
	var envelope map[string][]map[string]any
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.UseNumber()
	if err := decoder.Decode(&envelope); err != nil {
		return fmt.Errorf("decode inventory: %w", err)
	}
	items, exists := envelope[key]
	if !exists {
		return fmt.Errorf("API response is missing %q", key)
	}
	var headers, fields []string
	switch key {
	case "containers":
		headers = []string{"NAME", "STATE", "IP", "NETWORK", "IMAGE", "MEMORY(MiB)", "CPUS", "RESTART"}
		fields = []string{"id", "status", "ip", "network", "image", "memory_mib", "cpus", "restart"}
	case "networks":
		headers = []string{"NAME", "DRIVER", "SUBNET", "GATEWAY", "PARENT", "VLAN", "CONTAINERS"}
		fields = []string{"name", "driver", "subnet", "gateway", "parent", "vlan", "containers"}
	case "volumes":
		headers = []string{"NAME", "STATUS", "SIZE(MiB)", "USED(B)", "AVAILABLE(B)", "ATTACHED"}
		fields = []string{"name", "status", "size_mib", "used_bytes", "available_bytes", "attached_to"}
	case "images":
		headers = []string{"NAME", "DIGEST", "SIZE(B)", "MANAGED", "CREATED"}
		fields = []string{"name", "digest", "size_bytes", "managed", "created_at"}
	case "interfaces":
		headers = []string{"NAME", "UP", "WIRELESS", "MAC", "ADDRESSES"}
		fields = []string{"name", "up", "wireless", "mac", "addresses"}
	default:
		return fmt.Errorf("unsupported table %q", key)
	}
	table := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, strings.Join(headers, "\t")); err != nil {
		return err
	}
	for _, item := range items {
		cells := make([]string, len(fields))
		for index, field := range fields {
			value := item[field]
			if key == "containers" && field == "status" && item["operation"] != nil && item["operation"] != "" {
				value = item["operation"]
			}
			if key == "volumes" && (field == "used_bytes" || field == "available_bytes") &&
				item["status"] != nil && item["status"] != "ready" {
				value = nil
			}
			cells[index] = tableValue(value)
		}
		if _, err := fmt.Fprintln(table, strings.Join(cells, "\t")); err != nil {
			return err
		}
	}
	return table.Flush()
}

// API-sourced names and image references must not be interpreted as terminal
// escape sequences or inject extra rows into human-readable tables.
func tableValue(value any) string {
	if value == nil || value == "" {
		return "-"
	}
	if list, ok := value.([]any); ok {
		if len(list) == 0 {
			return "-"
		}
		values := make([]string, len(list))
		for index, item := range list {
			values[index] = tableValue(item)
		}
		return strings.Join(values, ",")
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, fmt.Sprint(value))
}
