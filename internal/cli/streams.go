// This file implements log following, attach and command execution.
package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pktyagi1/veloos/internal/runtime"
	"github.com/pktyagi1/veloos/internal/terminal"
	"golang.org/x/net/websocket"
	"golang.org/x/term"
)

func (c *command) logs(ctx context.Context, containerPath string, follow bool) error {
	if !follow {
		var result struct {
			Logs string `json:"logs"`
		}
		if _, err := c.client.request(ctx, "GET", containerPath+"/logs", nil, &result); err != nil {
			return err
		}
		if c.output == "json" {
			return c.writeJSON(result)
		}
		_, err := io.WriteString(c.out, result.Logs)
		return err
	}
	offset := int64(-1)
	generation := ""
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		var chunk runtime.LogChunk
		path := containerPath + "/logs?offset=" + strconv.FormatInt(offset, 10)
		if generation != "" {
			path += "&generation=" + url.QueryEscape(generation)
		}
		if _, err := c.client.request(ctx, "GET", path, nil, &chunk); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if chunk.Truncated {
			if _, err := fmt.Fprintln(c.errOut, "veloctl: log file rotated or truncated; some output may be missing or repeated; continuing from its recent tail"); err != nil {
				return err
			}
		}
		if chunk.Data != "" {
			if c.output == "json" {
				if err := c.writeJSON(chunk); err != nil {
					return err
				}
			} else if _, err := io.WriteString(c.out, chunk.Data); err != nil {
				return err
			}
		}
		offset = chunk.NextOffset
		generation = chunk.Generation
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (c *command) attach(ctx context.Context, args []string) error {
	fs := c.flags("attach", "attach NAME")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	name, err := nameArgument(fs)
	if err != nil {
		return err
	}
	return c.logs(ctx, "/api/v1/containers/"+url.PathEscape(name), true)
}

func (c *command) exec(ctx context.Context, args []string) error {
	delimiter := -1
	for index, arg := range args {
		if arg == "--" {
			delimiter = index
			break
		}
	}
	if delimiter < 0 || delimiter == len(args)-1 {
		return errors.New("usage: veloctl exec [-t|--tty] NAME -- COMMAND [ARG ...]")
	}
	fs := c.flags("exec", "exec NAME -- COMMAND [ARG ...]")
	var tty, stdin bool
	fs.BoolVar(&tty, "t", false, "allocate an interactive terminal")
	fs.BoolVar(&tty, "tty", false, "allocate an interactive terminal")
	fs.BoolVar(&stdin, "i", false, "keep stdin open (requires --tty)")
	for index, arg := range args[:delimiter] {
		if arg == "-it" || arg == "-ti" {
			args[index] = "-t"
			stdin = true
		}
	}
	if err := parseFlags(fs, args[:delimiter]); err != nil {
		return err
	}
	if stdin && !tty {
		return errors.New("-i requires -t; interactive stdin uses a terminal session")
	}
	name, err := nameArgument(fs)
	if err != nil {
		return err
	}
	commandArgs := args[delimiter+1:]
	if commandArgs[0] == "" {
		return errors.New("exec command must not be empty")
	}
	if tty {
		return c.execTerminal(ctx, name, commandArgs)
	}
	if len(commandArgs) > 64 {
		return errors.New("exec accepts at most 64 command arguments")
	}
	for _, arg := range commandArgs {
		if len(arg) > 4096 {
			return errors.New("exec arguments must be no more than 4096 bytes")
		}
	}
	if commandArgs[0] == "" {
		return errors.New("exec command must not be empty")
	}
	var result runtime.ExecResult
	path := "/api/v1/containers/" + url.PathEscape(name) + "/exec"
	if _, err := c.client.request(ctx, "POST", path, runtime.ExecRequest{Args: commandArgs}, &result); err != nil {
		return err
	}
	if c.output == "json" {
		if err := c.writeJSON(result); err != nil {
			return err
		}
	} else {
		if _, err := io.WriteString(c.out, result.Stdout); err != nil {
			return err
		}
		if _, err := io.WriteString(c.errOut, result.Stderr); err != nil {
			return err
		}
	}
	if result.Truncated {
		if _, err := fmt.Fprintln(c.errOut, "veloctl: command output truncated at 512 KiB"); err != nil {
			return err
		}
	}
	if result.ExitCode != 0 {
		return &ExitError{Code: int(result.ExitCode)}
	}
	return nil
}

func (c *command) execTerminal(ctx context.Context, name string, args []string) (resultErr error) {
	input, inputOK := c.in.(*os.File)
	output, outputOK := c.out.(*os.File)
	if !inputOK || !outputOK || !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(output.Fd())) {
		return errors.New("interactive exec requires stdin and stdout to be terminals")
	}
	width, height, err := term.GetSize(int(output.Fd()))
	if err != nil {
		return fmt.Errorf("read terminal size: %w", err)
	}
	if width < 1 || height < 1 {
		return errors.New("terminal dimensions must be positive")
	}
	termType, err := terminalType()
	if err != nil {
		return err
	}
	state, err := term.MakeRaw(int(input.Fd()))
	if err != nil {
		return fmt.Errorf("enable terminal mode: %w", err)
	}
	defer func() {
		if err := term.Restore(int(input.Fd()), state); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("restore local terminal: %w", err))
		}
	}()

	server, err := url.Parse(c.client.server)
	if err != nil {
		return fmt.Errorf("parse VeloOS server: %w", err)
	}
	location := *server
	if location.Scheme == "https" {
		location.Scheme = "wss"
	} else {
		location.Scheme = "ws"
	}
	location.Path = "/api/v1/containers/" + url.PathEscape(name) + "/terminal"
	query := location.Query()
	query.Set("csrf", c.session.CSRF)
	location.RawQuery = query.Encode()
	config, err := websocket.NewConfig(location.String(), c.client.server)
	if err != nil {
		return fmt.Errorf("configure terminal connection: %w", err)
	}
	config.Header.Set("Cookie", (&http.Cookie{Name: sessionCookie, Value: c.session.Cookie}).String())
	config.Dialer = &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialServerWebsocket(ctx, config, c.client.tls, c.client.local)
	if err != nil {
		return err
	}
	defer conn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	startFrame, err := terminal.EncodeStart(terminal.Start{
		Args: args, Term: termType, Width: uint32(width), Height: uint32(height),
	})
	if err != nil {
		return err
	}
	if err := websocket.Message.Send(conn, startFrame); err != nil {
		return fmt.Errorf("start terminal session: %w", err)
	}
	if err := websocket.Message.Send(conn, terminal.EncodeSize(uint32(width), uint32(height))); err != nil {
		return fmt.Errorf("set terminal size: %w", err)
	}

	done := make(chan struct{})
	defer close(done)
	inputErrors := make(chan error, 1)
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := input.Read(buffer)
			if n > 0 {
				frame := terminal.EncodeMessage(terminal.TypeInput, string(buffer[:n]))
				if sendErr := websocket.Message.Send(conn, frame); sendErr != nil {
					select {
					case inputErrors <- fmt.Errorf("send terminal input: %w", sendErr):
					default:
					}
					_ = conn.Close()
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					select {
					case inputErrors <- fmt.Errorf("read terminal input: %w", err):
					default:
					}
				}
				_ = websocket.Message.Send(conn, []byte{terminal.TypeCloseStdin})
				return
			}
			select {
			case <-done:
				return
			default:
			}
		}
	}()

	resizeSignals := make(chan os.Signal, 1)
	signal.Notify(resizeSignals, syscall.SIGWINCH)
	defer signal.Stop(resizeSignals)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-resizeSignals:
				w, h, err := term.GetSize(int(output.Fd()))
				if err != nil || w < 1 || h < 1 {
					continue
				}
				if err := websocket.Message.Send(conn, terminal.EncodeSize(uint32(w), uint32(h))); err != nil {
					select {
					case inputErrors <- fmt.Errorf("send terminal resize: %w", err):
					default:
					}
					_ = conn.Close()
					return
				}
			}
		}
	}()

	for {
		var raw []byte
		if err := websocket.Message.Receive(conn, &raw); err != nil {
			select {
			case inputErr := <-inputErrors:
				return inputErr
			default:
			}
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("read terminal output: %w", err)
		}
		frame, err := terminal.Decode(raw)
		if err != nil {
			return err
		}
		switch frame.Type {
		case terminal.TypeOutput:
			if _, err := output.Write(frame.Data); err != nil {
				return fmt.Errorf("write terminal output: %w", err)
			}
		case terminal.TypeExit:
			if frame.Code != 0 {
				return &ExitError{Code: int(frame.Code)}
			}
			return nil
		case terminal.TypeError:
			return errors.New(strings.TrimSpace(string(frame.Data)))
		default:
			return errors.New("received an invalid terminal server frame")
		}
	}
}

func terminalType() (string, error) {
	value := os.Getenv("TERM")
	if value == "" {
		return "xterm-256color", nil
	}
	if err := runtime.ValidateTerminalType(value); err != nil {
		return "", fmt.Errorf("invalid TERM value: %w", err)
	}
	return value, nil
}

func dialServerWebsocket(ctx context.Context, config *websocket.Config, tlsConfig *tls.Config, requireLoopback bool) (*websocket.Conn, error) {
	address := config.Location.Host
	if _, _, err := net.SplitHostPort(address); err != nil {
		return nil, errors.New("terminal server URL must include an explicit port")
	}
	raw, err := config.Dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("connect terminal: %w", err)
	}
	peer, ok := raw.RemoteAddr().(*net.TCPAddr)
	if !ok || (requireLoopback && !peer.IP.IsLoopback()) || (!requireLoopback && peer.IP.IsLoopback()) {
		_ = raw.Close()
		return nil, errors.New("refusing a loopback/non-loopback terminal peer mismatch")
	}
	if err := raw.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("set terminal handshake deadline: %w", err)
	}
	if config.Location.Scheme == "wss" {
		secure := &tls.Config{MinVersion: tls.VersionTLS12}
		if tlsConfig != nil {
			secure = tlsConfig.Clone()
		}
		if secure.ServerName == "" {
			secure.ServerName = config.Location.Hostname()
		}
		secureConn := tls.Client(raw, secure)
		if err := secureConn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("verify terminal server certificate: %w", err)
		}
		raw = secureConn
	} else if config.Location.Scheme != "ws" {
		_ = raw.Close()
		return nil, errors.New("terminal URL must use ws or wss")
	}
	stopClose := context.AfterFunc(ctx, func() { _ = raw.Close() })
	conn, err := websocket.NewClient(config, raw)
	stopClose()
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("open terminal websocket: %w", err)
	}
	stopClose = context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	if err := raw.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("clear terminal handshake deadline: %w", err)
	}
	return conn, nil
}
