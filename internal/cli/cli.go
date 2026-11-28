// This file owns CLI startup, shared command state and command dispatch.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pktyagi1/veloos/internal/version"
)

const help = `veloctl - manage the current single-host VeloOS application

Usage: veloctl [global flags] COMMAND [flags]

  login [--username admin] [--password-stdin]
  logout                         Revoke and remove the saved session
  whoami                         Show the authenticated user (no tokens)
  container list|inspect|create|run|update|start|stop|kill|restart|delete|logs|exec|attach
  image list|pull|delete|prune
  apply -f FILE                 Apply a VeloOS App manifest
  down -f FILE                  Stop and remove its App-owned containers
  network   list|inspect|create|update|delete
  volume    list|inspect|create|resize|delete
  host      info|interfaces
  runtime                        Show containerd connectivity and version
  version                        Show the veloctl version

Docker-style aliases: ps, inspect, create, run, start, stop, kill, restart,
rm, logs, exec, attach, images, pull, rmi. Resource aliases: containers,
networks, volumes; ls and rm.

Global flags (before or after the command):
  --server URL          Saved endpoint, VELOOS_SERVER, or http://127.0.0.1:8080
  --server-ca PATH      Additional CA PEM file for a private HTTPS server
  --session-file PATH   Private session file (default: user config/veloos/cli/session.json)
  --output table|json   Tables for lists, JSON for details; use json in scripts
  --timeout 4m          HTTP request timeout; mutations are never retried

Use "veloctl COMMAND --help" or "veloctl RESOURCE ACTION --help" for options.
Exec is non-interactive by default; use "exec -t NAME -- COMMAND" for a terminal.
Attach follows output only.
Multi-host orchestration is not included.
`

type command struct {
	in         io.Reader
	out        io.Writer
	errOut     io.Writer
	client     *Client
	file       string
	output     string
	session    savedSession
	caCertPath string
}

type ExitError struct {
	Code int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("container command exited with code %d", e.Code)
}

// Run returns errors to main instead of exiting, so tests and future callers
// can exercise exactly the same parsing and HTTP behavior as the executable.
func Run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) error {
	if len(args) == 0 {
		_, err := io.WriteString(out, help)
		return err
	}
	globals := flag.NewFlagSet("veloctl", flag.ContinueOnError)
	globals.SetOutput(errOut)
	server := globals.String("server", os.Getenv("VELOOS_SERVER"), "VeloOS HTTP or HTTPS endpoint")
	serverCA := globals.String("server-ca", "", "additional CA PEM file for HTTPS")
	file := globals.String("session-file", "", "private session file")
	output := globals.String("output", "table", "table or json")
	timeout := globals.Duration("timeout", 4*time.Minute, "HTTP timeout")
	remaining, err := extractGlobals(globals, args)
	if err != nil {
		return err
	}
	if len(remaining) == 0 || remaining[0] == "help" ||
		(len(remaining) == 1 && (remaining[0] == "--help" || remaining[0] == "-h")) {
		_, err := io.WriteString(out, help)
		return err
	}
	if len(remaining) == 1 && (remaining[0] == "version" || remaining[0] == "--version") {
		_, err := fmt.Fprintln(out, "veloctl", version.Version)
		return err
	}
	if *output != "table" && *output != "json" {
		return errors.New("--output must be table or json")
	}
	if *timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	// Help must not require a configuration directory, daemon or login.
	c := &command{in: in, out: out, errOut: errOut, output: *output}
	groupHelp := len(remaining) == 1 && (remaining[0] == "container" || remaining[0] == "containers" ||
		remaining[0] == "image" ||
		remaining[0] == "network" || remaining[0] == "networks" ||
		remaining[0] == "volume" || remaining[0] == "volumes" || remaining[0] == "host")
	if hasHelp(remaining) || groupHelp {
		return c.dispatch(ctx, remaining)
	}
	if *file == "" {
		directory, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("locate CLI configuration: %w", err)
		}
		*file = filepath.Join(directory, "veloos", "cli", "session.json")
	}
	c.file = *file
	c.session, err = loadSession(c.file)
	if err != nil {
		return err
	}
	if *server == "" {
		*server = c.session.Server
	}
	if *server == "" {
		*server = "http://127.0.0.1:8080"
	}
	normalized, err := validateServer(*server)
	if err != nil {
		return err
	}
	if *serverCA == "" && c.session.Server == normalized {
		*serverCA = c.session.CACertPath
	}
	if *serverCA != "" {
		*serverCA, err = filepath.Abs(*serverCA)
		if err != nil {
			return fmt.Errorf("resolve server CA path: %w", err)
		}
		if !strings.HasPrefix(normalized, "https://") {
			return errors.New("--server-ca requires an HTTPS server")
		}
	}
	if remaining[0] != "login" {
		if c.session.Cookie == "" {
			return errors.New("not signed in; run 'veloctl login' first")
		}
		if c.session.Server != normalized {
			return errors.New("saved session belongs to another server; log in to the selected server first")
		}
		if remaining[0] != "logout" && !time.Now().Before(c.session.Expires) {
			return errors.New("session expired; run 'veloctl login' again")
		}
	}
	c.client, err = newClientWithCA(normalized, *timeout, c.session, *serverCA)
	if err != nil {
		return err
	}
	c.caCertPath = *serverCA
	defer c.client.http.CloseIdleConnections()
	return c.dispatch(ctx, remaining)
}

func (c *command) dispatch(ctx context.Context, args []string) error {
	action, rest := args[0], args[1:]
	var err error
	switch action {
	case "login", "logout", "whoami":
		err = c.authentication(ctx, action, rest)
	case "container", "containers":
		err = c.container(ctx, rest)
	case "network", "networks":
		err = c.network(ctx, rest)
	case "image", "images":
		if action == "images" && len(rest) == 0 {
			rest = []string{"list"}
		}
		err = c.image(ctx, rest)
	case "volume", "volumes":
		err = c.volume(ctx, rest)
	case "ps":
		err = c.container(ctx, append([]string{"list"}, rest...))
	case "inspect", "create", "run", "start", "stop", "kill", "restart", "logs", "rm", "exec", "attach":
		err = c.container(ctx, append([]string{action}, rest...))
	case "pull":
		err = c.image(ctx, append([]string{"pull"}, rest...))
	case "rmi":
		err = c.image(ctx, append([]string{"delete"}, rest...))
	case "host":
		err = c.host(ctx, rest)
	case "apply":
		err = c.apply(ctx, rest)
	case "down":
		err = c.down(ctx, rest)
	case "runtime":
		fs := c.flags("runtime", "runtime")
		if err = parseFlags(fs, rest); err == nil {
			if fs.NArg() != 0 {
				return errors.New("runtime takes no arguments")
			}
			err = c.read(ctx, "/api/v1/runtime", "")
		}
	default:
		return fmt.Errorf("unknown command %q; run 'veloctl --help'", action)
	}
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}
