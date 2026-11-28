// This file implements container inventory, lifecycle and configuration commands.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"strings"

	"github.com/pktyagi1/veloos/internal/runtime"
)

func (c *command) container(ctx context.Context, args []string) error {
	action, rest := resourceAction(args)
	if action == "help" {
		_, err := fmt.Fprintln(c.out, `Usage: veloctl container ACTION
  list                         List containers (alias: ps)
  inspect NAME                 Complete container details
  create NAME --image IMAGE    Create without starting
  run NAME --image IMAGE       Create and start (not an interactive shell)
  create|run -f FILE           Full API create JSON; use - for stdin
  update NAME -f FILE          Replace the complete configuration
  start|stop|kill|restart NAME  Power operations; stop is graceful
  delete NAME                  Delete a stopped container; keep its volumes
  logs NAME [-f|--follow]      Print recent logs or follow new output
  exec [-t] NAME -- COMMAND   Run a command; -t allocates an interactive terminal
  attach NAME                  Follow output only
Use ACTION --help for flags. Arguments after -- become the container command.`)
		return err
	}
	fs := c.flags("container "+action, "container "+action+" [NAME] [flags]")
	switch action {
	case "exec":
		return c.exec(ctx, rest)
	case "attach":
		return c.attach(ctx, rest)
	case "create", "run":
		return c.createContainer(ctx, action, fs, rest)
	case "update":
		file := fs.String("f", "", "complete update JSON file, or - for stdin (replaces settings, not a patch)")
		restart := fs.Bool("restart-if-needed", false, "allow a restart to apply configuration changes")
		if err := parseFlags(fs, rest); err != nil {
			return err
		}
		name, err := nameArgument(fs)
		if err != nil {
			return err
		}
		var input runtime.UpdateRequest
		if err := c.readFile(*file, &input); err != nil {
			return err
		}
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "restart-if-needed" {
				input.RestartIfNeeded = *restart
			}
		})
		var result json.RawMessage
		if _, err := c.client.request(ctx, "PUT", "/api/v1/containers/"+url.PathEscape(name), input, &result); err != nil {
			return err
		}
		return c.writeJSON(result)
	case "list", "inspect", "logs", "start", "stop", "kill", "restart", "delete":
		follow := false
		if action == "logs" {
			fs.BoolVar(&follow, "f", false, "follow new output until interrupted")
			fs.BoolVar(&follow, "follow", false, "follow new output until interrupted")
		}
		if err := parseFlags(fs, rest); err != nil {
			return err
		}
		if action == "list" {
			if fs.NArg() != 0 {
				return errors.New("container list takes no arguments")
			}
			return c.read(ctx, "/api/v1/containers", "containers")
		}
		name, err := nameArgument(fs)
		if err != nil {
			return err
		}
		path := "/api/v1/containers/" + url.PathEscape(name)
		switch action {
		case "inspect":
			return c.read(ctx, path, "")
		case "logs":
			return c.logs(ctx, path, follow)
		case "delete":
			return c.mutate(ctx, "DELETE", path, nil, "container", action, name)
		default:
			return c.mutate(ctx, "POST", path+"/"+action, nil, "container", action, name)
		}
	default:
		return fmt.Errorf("unknown container action %q", action)
	}
}

func (c *command) createContainer(ctx context.Context, action string, fs *flag.FlagSet, args []string) error {
	file := fs.String("f", "", "full create JSON file, or - for stdin; cannot combine with configuration flags")
	input := runtime.CreateRequest{}
	fs.StringVar(&input.Image, "image", "", "OCI image reference")
	fs.StringVar(&input.Network, "network", "default", "network name or none")
	fs.StringVar(&input.StaticIP, "ip", "", "static IPv4 address")
	fs.StringVar(&input.Restart, "restart", "no", "no, on-failure, always or unless-stopped")
	fs.IntVar(&input.MemoryMiB, "memory-mib", 128, "memory limit in MiB")
	fs.Float64Var(&input.CPUs, "cpus", 0, "CPU limit; 0 means unlimited")
	fs.IntVar(&input.PidsLimit, "pids-limit", 128, "process limit")
	var env, ports, mounts stringList
	fs.Var(&env, "env", "KEY=VALUE (repeatable)")
	fs.Var(&ports, "publish", "[IPv4:]HOST:CONTAINER[/tcp|udp] (repeatable)")
	fs.Var(&mounts, "mount", "type=volume|host_path,source=SOURCE,target=/PATH[,read_only=true|false][,selinux=private|shared] (repeatable)")
	var commandArgs []string
	for index, arg := range args {
		if arg == "--" {
			commandArgs, args = args[index+1:], args[:index]
			break
		}
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *file != "" {
		otherFlags := false
		fs.Visit(func(f *flag.Flag) { otherFlags = otherFlags || f.Name != "f" })
		if fs.NArg() != 0 || otherFlags || len(commandArgs) > 0 {
			return errors.New("-f cannot be combined with a name, configuration flags or command arguments")
		}
		input = runtime.CreateRequest{}
		if err := c.readFile(*file, &input); err != nil {
			return err
		}
	} else {
		name, err := nameArgument(fs)
		if err != nil {
			return err
		}
		input.ID, input.Args = name, commandArgs
		input.Env = make(map[string]string)
		for _, item := range env {
			key, value, ok := strings.Cut(item, "=")
			if !ok {
				return fmt.Errorf("--env %q requires KEY=VALUE", item)
			}
			if _, exists := input.Env[key]; exists {
				return fmt.Errorf("duplicate environment key %q", key)
			}
			input.Env[key] = value
		}
		for _, item := range ports {
			port, err := parsePort(item)
			if err != nil {
				return err
			}
			input.Ports = append(input.Ports, port)
		}
		for _, item := range mounts {
			mount, err := parseMount(item)
			if err != nil {
				return err
			}
			input.Mounts = append(input.Mounts, mount)
		}
	}
	if err := runtime.ValidateCreate(input); err != nil {
		return err
	}
	if _, err := c.client.request(ctx, "POST", "/api/v1/containers", input, nil); err != nil {
		return err
	}
	if action == "run" {
		if _, err := c.client.request(ctx, "POST", "/api/v1/containers/"+url.PathEscape(input.ID)+"/start", nil, nil); err != nil {
			return fmt.Errorf("container %s was created but could not be started (not deleted): %w", input.ID, err)
		}
	}
	return c.success("container", action, input.ID)
}
