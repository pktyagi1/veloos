// This file shares resource command helpers and handles host/runtime inventory.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"strings"
)

func resourceAction(args []string) (string, []string) {
	if len(args) == 0 {
		return "help", nil
	}
	action := args[0]
	switch action {
	case "ls":
		action = "list"
	case "rm":
		action = "delete"
	case "-h", "--help":
		action = "help"
	}
	return action, args[1:]
}

func nameArgument(fs *flag.FlagSet) (string, error) {
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return "", errors.New("exactly one resource name is required")
	}
	name := fs.Arg(0)
	// Escaping alone does not stop dot-segments from being normalized by an
	// HTTP router. Reject path separators and traversal before sending.
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\?#\r\n") {
		return "", errors.New("resource name must not contain path separators, dot-segments or URL delimiters")
	}
	return name, nil
}

// Network and volume details come from their existing inventory endpoints;
// no duplicate server routes or direct runtime access are needed.
func (c *command) inventoryAction(ctx context.Context, resource, key, action string, fs *flag.FlagSet, args []string) error {
	if action != "list" && action != "inspect" && action != "delete" {
		return fmt.Errorf("unknown %s action %q", resource, action)
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	path := "/api/v1/" + key
	if action == "list" {
		if fs.NArg() != 0 {
			return fmt.Errorf("%s list takes no arguments", resource)
		}
		return c.read(ctx, path, key)
	}
	name, err := nameArgument(fs)
	if err != nil {
		return err
	}
	if action == "delete" {
		return c.mutate(ctx, "DELETE", path+"/"+url.PathEscape(name), nil, resource, action, name)
	}
	var result map[string][]json.RawMessage
	if _, err := c.client.request(ctx, "GET", path, nil, &result); err != nil {
		return err
	}
	items, exists := result[key]
	if !exists {
		return fmt.Errorf("API response is missing %q", key)
	}
	for _, item := range items {
		var identity struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(item, &identity); err != nil {
			return err
		}
		if identity.Name == name {
			return c.writeJSON(item)
		}
	}
	return fmt.Errorf("%s %q not found", resource, name)
}

func (c *command) host(ctx context.Context, args []string) error {
	action, rest := resourceAction(args)
	if action == "help" {
		_, err := fmt.Fprintln(c.out, "Usage: veloctl host info|interfaces\nHost readiness diagnostics remain available as: velod check")
		return err
	}
	fs := c.flags("host "+action, "host "+action)
	if err := parseFlags(fs, rest); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("host commands take no arguments")
	}
	switch action {
	case "info":
		return c.read(ctx, "/api/v1/host/vitals", "")
	case "interfaces":
		return c.read(ctx, "/api/v1/host/interfaces", "interfaces")
	default:
		return fmt.Errorf("unknown host action %q", action)
	}
}

func (c *command) mutate(ctx context.Context, method, path string, input any, resource, action, name string) error {
	if _, err := c.client.request(ctx, method, path, input, nil); err != nil {
		return err
	}
	return c.success(resource, action, name)
}
