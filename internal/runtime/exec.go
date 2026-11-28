package runtime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"syscall"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/errdefs"
)

const (
	maxExecArgs     = 64
	maxExecArgBytes = 4096
	maxExecOutput   = 512 * 1024
	maxExecBody     = 32 * 1024
)

type ExecResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  uint32 `json:"exit_code"`
	Truncated bool   `json:"truncated"`
}

type ExecRequest struct {
	Args []string `json:"args"`
}

type boundedExecOutput struct {
	mu        sync.Mutex
	stdout    strings.Builder
	stderr    strings.Builder
	remaining int
	truncated bool
}

func (o *boundedExecOutput) write(target *strings.Builder, data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	written := len(data)
	if len(data) > o.remaining {
		data = data[:o.remaining]
		o.truncated = true
	}
	_, _ = target.Write(data)
	o.remaining -= len(data)
	return written, nil
}

func (o *boundedExecOutput) WriteStdout(data []byte) (int, error) {
	return o.write(&o.stdout, data)
}

func (o *boundedExecOutput) WriteStderr(data []byte) (int, error) {
	return o.write(&o.stderr, data)
}

func (o *boundedExecOutput) result(code uint32) ExecResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	return ExecResult{
		Stdout: o.stdout.String(), Stderr: o.stderr.String(),
		ExitCode: code, Truncated: o.truncated,
	}
}

// ValidateExecArgs checks command arguments against the exec API limits.
func ValidateExecArgs(args []string) error {
	if len(args) == 0 || len(args) > maxExecArgs {
		return fmt.Errorf("%w: exec requires 1-%d command arguments", errdefs.ErrInvalidArgument, maxExecArgs)
	}
	total := 0
	for index, arg := range args {
		if len(arg) > maxExecArgBytes || (index == 0 && arg == "") {
			return fmt.Errorf("%w: exec arguments must be 1-%d bytes", errdefs.ErrInvalidArgument, maxExecArgBytes)
		}
		total += len(arg)
	}
	if total > maxExecBody {
		return fmt.Errorf("%w: exec arguments exceed %d bytes", errdefs.ErrInvalidArgument, maxExecBody)
	}
	if args[0] == "" {
		return fmt.Errorf("%w: exec command must not be empty", errdefs.ErrInvalidArgument)
	}
	return nil
}

// ValidateTerminalType accepts safe TERM values suitable for a process environment.
func ValidateTerminalType(value string) error {
	if len(value) > 128 {
		return fmt.Errorf("%w: terminal type exceeds 128 bytes", errdefs.ErrInvalidArgument)
	}
	for _, char := range value {
		if !(char >= 'a' && char <= 'z') && !(char >= 'A' && char <= 'Z') &&
			!(char >= '0' && char <= '9') && char != '.' && char != '_' &&
			char != '+' && char != '-' {
			return fmt.Errorf("%w: terminal type contains an unsupported character", errdefs.ErrInvalidArgument)
		}
	}
	return nil
}

func (c *Containerd) Exec(ctx context.Context, id string, args []string) (ExecResult, error) {
	if err := ValidateExecArgs(args); err != nil {
		return ExecResult{}, err
	}
	c.mutation.Lock()
	defer c.mutation.Unlock()

	container, _, err := c.managedContainer(ctx, id)
	if err != nil {
		return ExecResult{}, err
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		return ExecResult{}, fmt.Errorf("load container task: %w", err)
	}
	if status, err := task.Status(ctx); err != nil {
		return ExecResult{}, fmt.Errorf("read container task status: %w", err)
	} else if status.Status != client.Running {
		return ExecResult{}, fmt.Errorf("%w: exec requires a running container", errdefs.ErrFailedPrecondition)
	}
	spec, err := task.Spec(ctx)
	if err != nil {
		return ExecResult{}, fmt.Errorf("read container process specification: %w", err)
	}
	if spec.Process == nil {
		return ExecResult{}, fmt.Errorf("%w: container has no process specification", errdefs.ErrFailedPrecondition)
	}
	processSpec := *spec.Process
	processSpec.Args = append([]string(nil), args...)
	processSpec.Terminal = false

	output := &boundedExecOutput{remaining: maxExecOutput}
	process, err := task.Exec(ctx, "veloos-exec-"+rand.Text(), &processSpec,
		cio.NewCreator(cio.WithStreams(nil, execWriter{output.WriteStdout}, execWriter{output.WriteStderr})))
	if err != nil {
		return ExecResult{}, fmt.Errorf("create exec process: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, err := process.Delete(cleanup); err != nil {
			_ = process.Kill(cleanup, syscall.SIGKILL)
			_, _ = process.Delete(cleanup)
		}
	}()
	statuses, err := process.Wait(ctx)
	if err != nil {
		return ExecResult{}, fmt.Errorf("wait for exec process: %w", err)
	}
	if err := process.Start(ctx); err != nil {
		return ExecResult{}, fmt.Errorf("start exec process: %w", err)
	}
	select {
	case status := <-statuses:
		code, _, err := status.Result()
		if err != nil {
			return ExecResult{}, fmt.Errorf("read exec process exit status: %w", err)
		}
		return output.result(code), nil
	case <-ctx.Done():
		return ExecResult{}, fmt.Errorf("exec timed out or was cancelled: %w", ctx.Err())
	}
}

func (c *Containerd) ExecTerminal(ctx context.Context, id string, args []string, terminalType string, stdin io.Reader, stdout io.Writer, initialSize TerminalSize, resizes <-chan TerminalSize) (exitCode uint32, resultErr error) {
	if err := ValidateExecArgs(args); err != nil {
		return 0, err
	}
	if err := ValidateTerminalType(terminalType); err != nil {
		return 0, err
	}
	if initialSize.Width == 0 || initialSize.Height == 0 ||
		initialSize.Width > 8192 || initialSize.Height > 8192 {
		return 0, fmt.Errorf("%w: terminal size must be between 1 and 8192 columns and rows", errdefs.ErrInvalidArgument)
	}

	c.mutation.Lock()
	process, statuses, err := c.startTerminalProcess(ctx, id, args, terminalType, stdin, stdout, initialSize)
	c.mutation.Unlock()
	if err != nil {
		return 0, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, deleteErr := process.Delete(cleanup); deleteErr != nil {
			killErr := process.Kill(cleanup, syscall.SIGKILL)
			_, retryErr := process.Delete(cleanup)
			if retryErr != nil {
				cleanupErr := errors.Join(deleteErr, killErr, retryErr)
				resultErr = errors.Join(resultErr, fmt.Errorf("clean up terminal process %s: %w", process.ID(), cleanupErr))
			}
		}
	}()
	defer func() {
		if closer, ok := stdin.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("close terminal input: %w", err))
			}
		}
	}()

	resizeErrors := make(chan error, 1)
	resizeCtx, stopResizes := context.WithCancel(ctx)
	defer stopResizes()
	go func() {
		for {
			select {
			case <-resizeCtx.Done():
				return
			case size, ok := <-resizes:
				if !ok {
					return
				}
				if size.Width == 0 || size.Height == 0 ||
					size.Width > 8192 || size.Height > 8192 {
					select {
					case resizeErrors <- fmt.Errorf("%w: invalid terminal size", errdefs.ErrInvalidArgument):
					default:
					}
					return
				}
				if err := process.Resize(resizeCtx, size.Width, size.Height); err != nil {
					select {
					case resizeErrors <- fmt.Errorf("resize terminal: %w", err):
					default:
					}
					return
				}
			}
		}
	}()

	select {
	case status := <-statuses:
		code, _, err := status.Result()
		if err != nil {
			return 0, fmt.Errorf("read terminal process exit status: %w", err)
		}
		return code, nil
	case err := <-resizeErrors:
		return 0, err
	case <-ctx.Done():
		return 0, fmt.Errorf("terminal session cancelled: %w", ctx.Err())
	}
}

func (c *Containerd) startTerminalProcess(ctx context.Context, id string, args []string, terminalType string, stdin io.Reader, stdout io.Writer, size TerminalSize) (client.Process, <-chan client.ExitStatus, error) {
	container, _, err := c.managedContainer(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("load container task: %w", err)
	}
	if status, err := task.Status(ctx); err != nil {
		return nil, nil, fmt.Errorf("read container task status: %w", err)
	} else if status.Status != client.Running {
		return nil, nil, fmt.Errorf("%w: exec requires a running container", errdefs.ErrFailedPrecondition)
	}
	spec, err := task.Spec(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read container process specification: %w", err)
	}
	if spec.Process == nil {
		return nil, nil, fmt.Errorf("%w: container has no process specification", errdefs.ErrFailedPrecondition)
	}
	processSpec := *spec.Process
	processSpec.Args = append([]string(nil), args...)
	processSpec.Terminal = true
	if terminalType != "" {
		processSpec.Env = setEnvironmentValue(processSpec.Env, "TERM", terminalType)
	}
	process, err := task.Exec(ctx, "veloos-tty-"+rand.Text(), &processSpec,
		cio.NewCreator(cio.WithStreams(stdin, stdout, nil), cio.WithTerminal))
	if err != nil {
		return nil, nil, fmt.Errorf("create terminal process: %w", err)
	}
	cleanup := func(cause error) error {
		cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, deleteErr := process.Delete(cleanupContext); deleteErr != nil {
			killErr := process.Kill(cleanupContext, syscall.SIGKILL)
			_, retryErr := process.Delete(cleanupContext)
			if killErr != nil || retryErr != nil {
				return fmt.Errorf("%w; terminal process cleanup failed: delete: %v, kill: %v, retry: %v", cause, deleteErr, killErr, retryErr)
			}
		}
		return cause
	}
	statuses, err := process.Wait(ctx)
	if err != nil {
		return nil, nil, cleanup(fmt.Errorf("wait for terminal process: %w", err))
	}
	if err := process.Start(ctx); err != nil {
		return nil, nil, cleanup(fmt.Errorf("start terminal process: %w", err))
	}
	if err := process.Resize(ctx, size.Width, size.Height); err != nil {
		return nil, nil, cleanup(fmt.Errorf("set initial terminal size: %w", err))
	}
	return process, statuses, nil
}

func setEnvironmentValue(environment []string, key, value string) []string {
	result := make([]string, 0, len(environment)+1)
	for _, item := range environment {
		name, _, ok := strings.Cut(item, "=")
		if !ok || name != key {
			result = append(result, item)
		}
	}
	return append(result, key+"="+value)
}

type execWriter struct {
	write func([]byte) (int, error)
}

func (w execWriter) Write(data []byte) (int, error) { return w.write(data) }
