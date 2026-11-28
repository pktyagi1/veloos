// This file tracks which container operation is in progress right now.
//
// Why? Some operations take a while: a graceful stop may wait up to
// stopGracePeriod (10 s) for a program that ignores SIGTERM, such as a shell
// running as the container's first process. Without tracking, the console
// would keep showing "running" and an enabled Stop button during that time,
// and the user would click again and again. With tracking:
//   - List reports e.g. "stopping", so every browser shows the real state;
//   - a second request for the same container is refused with a clear message
//     instead of silently waiting in line behind the first one.
package runtime

import (
	"context"
	"fmt"
	"syscall"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
)

// Names of the operations, as shown in the console ("Stopping...").
const (
	OperationStarting      = "starting"
	OperationStopping      = "stopping"
	OperationKilling       = "killing"
	OperationRestarting    = "restarting"
	OperationDeleting      = "deleting"
	OperationReconfiguring = "reconfiguring"
)

// beginOperation records that operation has started on container id. It
// fails if another operation on the same container is still in progress.
// Call the returned function (usually with defer) when the operation ends.
//
// It is called BEFORE waiting for c.mutation, so an operation that is queued
// behind another container's slow stop is already visible in the console.
func (c *Containerd) beginOperation(id, operation string) (func(), error) {
	// The name becomes a map key and appears in messages: validate it first.
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("%w: invalid container name", errdefs.ErrInvalidArgument)
	}
	c.stateLock.Lock()
	defer c.stateLock.Unlock()
	if current, busy := c.operations[id]; busy {
		return nil, fmt.Errorf("%w: container %s is already %s; wait until that finishes", errdefs.ErrFailedPrecondition, id, current)
	}
	c.operations[id] = operation
	return func() {
		c.stateLock.Lock()
		defer c.stateLock.Unlock()
		delete(c.operations, id)
	}, nil
}

// operation returns the operation in progress on container id, or "".
func (c *Containerd) operation(id string) string {
	c.stateLock.Lock()
	defer c.stateLock.Unlock()
	return c.operations[id]
}

// escalateStop turns a graceful stop that is in progress into a forced one by
// sending SIGKILL now, like holding a PC's power button while it shuts down.
// The graceful Stop that is already waiting notices the exit and finishes the
// cleanup (task removal, network release) as usual.
//
// It deliberately does not take c.mutation: the graceful Stop holds it while
// it waits, and waiting for it here would defeat the purpose.
func (c *Containerd) escalateStop(ctx context.Context, id string) error {
	container, _, err := c.managedContainer(ctx, id)
	if err != nil {
		return err
	}
	task, err := container.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		return nil // already gone: the graceful stop has finished meanwhile
	}
	if err != nil {
		return fmt.Errorf("read task: %w", err)
	}
	if err := task.Kill(ctx, syscall.SIGKILL, client.WithKillAll); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("force task termination: %w", err)
	}
	return nil
}
