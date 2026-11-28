// This file implements restart policies with a small "supervisor": a loop that
// runs every few seconds, looks for containers whose process has ended, and
// decides what to do about each one.
//
// Why does velod do this itself instead of letting containerd restart things?
//
//	Every start must also set up networking (see startTask), which only velod
//	knows how to do. Keeping the logic here also makes it easy to read and test.
//	The trade-off: automatic restarts only happen while velod is running. When
//	velod starts (for example after a reboot) it first applies the "always"
//	rule below, then the first pass immediately starts every container whose
//	policy says it should be running.
//
// "always" versus "unless-stopped" (the same rules as Docker):
//
//	While velod runs, a manual Stop cancels restarts for both policies. The
//	difference appears when velod starts again: "always" containers that the
//	user stopped are started again, "unless-stopped" containers stay stopped.
//	Containers that were created but never started stay stopped for both.
//
// The loop compares what the user wants (desiredLabel = "running") with what is
// actually happening (the task has exited). Making reality match the wish is
// called "reconciliation", and it is the same idea the cluster scheduler will
// use later.
package runtime

import (
	"context"
	"log/slog"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
)

const (
	superviseInterval = 3 * time.Second  // how often the loop checks containers
	supervisePassTime = 30 * time.Second // time limit for one pass
	maxRestartDelay   = time.Minute      // longest wait between restart attempts
	stableRunTime     = 10 * time.Second // running this long counts as a successful start
)

// restartState is what the supervisor remembers about one container. It lives
// only in memory, so the restart counter starts at 0 again when velod restarts.
type restartState struct {
	restarts int       // automatic restarts so far (shown in the console)
	failures int       // restarts in a row that did not stay up; controls the delay
	waiting  bool      // the exit has been handled; we are waiting for retryAt
	retryAt  time.Time // earliest time for the next restart attempt
	started  time.Time // when the current run began
}

// restartDelay doubles with each consecutive failure: 1s, 2s, 4s ... up to
// maxRestartDelay. This "exponential backoff" stops a crashing container from
// being restarted in a tight loop and wasting the host's resources.
func restartDelay(failures int) time.Duration {
	if failures > 6 { // 1s << 6 = 64s, already above the cap
		return maxRestartDelay
	}
	return min(time.Second<<failures, maxRestartDelay)
}

// shouldRestart applies a restart policy to an exit.
// exitCode is -1 when unknown (the task disappeared, e.g. after a reboot).
func shouldRestart(policy string, exitCode int64) bool {
	switch policy {
	case RestartAlways, RestartUnlessStopped:
		return true
	case RestartOnFailure:
		return exitCode != 0
	default:
		return false
	}
}

// resumeOnStartup reports whether velod should start a container again when
// velod itself starts: only "always" containers that the user stopped.
func resumeOnStartup(policy string, labels map[string]string) bool {
	return policy == RestartAlways &&
		labels[desiredLabel] == desiredStopped &&
		labels[stoppedByUserLabel] == "true"
}

// Supervise runs the reconciliation loop until ctx is cancelled.
// main.go starts it in a goroutine next to the web server, once per velod run.
func (c *Containerd) Supervise(ctx context.Context, logger *slog.Logger) {
	logCtx, stopLogs := context.WithCancel(ctx)
	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		c.superviseLogs(logCtx, logger)
	}()
	defer func() {
		stopLogs()
		<-logsDone
	}()
	c.resumeStopped(ctx, logger)
	// Firewall rules may have been lost (reboot, firewall reload), so install
	// the isolation between networks again.
	c.mutation.Lock()
	err := c.syncIsolation(ctx)
	c.mutation.Unlock()
	if err != nil {
		logger.Warn("could not install network isolation rules", "error", err)
	}

	ticker := time.NewTicker(superviseInterval)
	defer ticker.Stop()
	for {
		// Run one pass right away, then once per tick.
		c.supervisePass(ctx, logger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// resumeStopped runs once when the supervisor starts. It marks the "always"
// containers that the user stopped as wanted again; the first supervise pass
// then starts them like any other container whose process has ended.
func (c *Containerd) resumeStopped(ctx context.Context, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, supervisePassTime)
	defer cancel()

	c.mutation.Lock()
	defer c.mutation.Unlock()

	containers, err := c.client.Containers(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("supervisor cannot list containers", "error", err)
		}
		return
	}
	for _, container := range containers {
		labels, err := container.Labels(ctx)
		if err != nil || labels[ownerLabel] != "true" {
			continue // unreadable or not ours; the regular pass reports problems
		}
		settings, err := decodeSettings(labels)
		if err != nil || !resumeOnStartup(settings.Restart, labels) {
			continue
		}
		if err := c.setLabels(ctx, container, map[string]string{desiredLabel: desiredRunning, stoppedByUserLabel: ""}); err != nil {
			logger.Warn("supervisor could not resume container", "container", container.ID(), "error", err)
			continue
		}
		logger.Info("resuming stopped container with restart policy always", "container", container.ID())
	}
}

// supervisePass checks every managed container once.
func (c *Containerd) supervisePass(ctx context.Context, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, supervisePassTime)
	defer cancel()

	// Hold the same lock as Start/Stop/Delete, so the supervisor never acts on
	// a container while the user is changing it.
	c.mutation.Lock()
	defer c.mutation.Unlock()

	// Put the firewall back if another program removed it (for example a
	// firewalld reload or "nft flush ruleset"). Only changes are logged, so a
	// lasting problem does not fill the log every few seconds.
	repaired, err := c.network.Repair(ctx)
	if repaired && err == nil {
		logger.Info("network firewall rules were missing or changed and have been restored")
	}
	if message := errorText(err); message != c.lastRepairError {
		if err != nil {
			logger.Warn("could not repair network firewall rules", "error", err)
		} else {
			logger.Info("network firewall rules are healthy again")
		}
		c.lastRepairError = message
	}

	if c.dns != nil {
		users, dnsErr := c.networkUsers(ctx)
		if dnsErr == nil {
			dnsErr = c.syncDNS(users)
		}
		if message := errorText(dnsErr); message != c.lastDNSError {
			if dnsErr != nil {
				logger.Warn("could not synchronize container DNS", "error", dnsErr)
			} else {
				logger.Info("container DNS is healthy again")
			}
			c.lastDNSError = message
		}
	}

	containers, err := c.client.Containers(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("supervisor cannot list containers", "error", err)
		}
		return
	}
	for _, container := range containers {
		if err := c.reconcile(ctx, container, time.Now(), logger); err != nil {
			logger.Warn("supervisor could not reconcile container", "container", container.ID(), "error", err)
		}
	}
}

// errorText returns err's message, or "" for nil.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// reconcile handles one container. It is called with c.mutation held.
func (c *Containerd) reconcile(ctx context.Context, container client.Container, now time.Time, logger *slog.Logger) error {
	labels, err := container.Labels(ctx)
	if err != nil {
		return err
	}
	if labels[ownerLabel] == "true" && labels[deletingLabel] == "true" {
		// Its deletion was interrupted and startup recovery did not finish it.
		if err := c.finishDeletion(ctx, container, labels); err != nil {
			return err
		}
		logger.Info("finished interrupted container deletion", "container", container.ID())
		return nil
	}
	if labels[ownerLabel] != "true" || labels[desiredLabel] != desiredRunning {
		return nil // not ours, or the user does not want it running
	}
	id := container.ID()

	exitCode := int64(-1) // unknown until we find an exited task
	task, err := container.Task(ctx, nil)
	switch {
	case errdefs.IsNotFound(err):
		// No task at all: velod or the host restarted since it last ran.
	case err != nil:
		return err
	default:
		status, err := task.Status(ctx)
		if err != nil {
			return err
		}
		if status.Status != client.Stopped {
			// Still running. After stableRunTime, forget earlier failures so the
			// next crash starts again with a short delay.
			c.updateState(id, func(state *restartState) {
				if !state.started.IsZero() && now.Sub(state.started) >= stableRunTime {
					state.failures = 0
				}
			})
			return nil
		}
		exitCode = int64(status.ExitStatus)
	}

	settings, err := decodeSettings(labels)
	if err != nil {
		return err
	}

	// The process has ended, although the user wanted it running.
	var waiting bool
	var retryAt time.Time
	c.updateState(id, func(state *restartState) { waiting, retryAt = state.waiting, state.retryAt })

	if !waiting {
		// First time we see this exit: release its IP address and ports so
		// they are not held by a dead container.
		if err := c.releaseNetwork(ctx, container, settings); err != nil {
			return err
		}
		if !shouldRestart(settings.Restart, exitCode) {
			logger.Info("container exited", "container", id, "exit_code", exitCode, "restart", settings.Restart)
			c.forgetState(id)
			return c.setLabels(ctx, container, map[string]string{desiredLabel: desiredStopped})
		}
		c.updateState(id, func(state *restartState) {
			state.waiting = true
			state.retryAt = now.Add(restartDelay(state.failures))
			retryAt = state.retryAt
		})
		logger.Info("container exited; restart scheduled", "container", id, "exit_code", exitCode, "restart", settings.Restart, "at", retryAt.Format(time.RFC3339))
		return nil
	}
	if now.Before(retryAt) {
		return nil // still waiting for the backoff delay to pass
	}

	// Time to restart.
	err = c.startTask(ctx, container, settings)
	c.updateState(id, func(state *restartState) {
		state.restarts++
		state.failures++
		if err != nil {
			// Try again later, with a longer delay.
			state.retryAt = now.Add(restartDelay(state.failures))
			return
		}
		state.waiting = false
		state.started = now
	})
	if err != nil {
		return err
	}
	logger.Info("container restarted", "container", id, "restart", settings.Restart)
	return nil
}

// updateState runs change on the container's restart state, creating it if
// needed. All access goes through this helper and its own lock, because List
// reads the restart counter without holding c.mutation.
func (c *Containerd) updateState(id string, change func(*restartState)) {
	c.stateLock.Lock()
	defer c.stateLock.Unlock()
	state, exists := c.restartStates[id]
	if !exists {
		state = &restartState{}
		c.restartStates[id] = state
	}
	change(state)
}

// forgetState removes a container's restart state.
func (c *Containerd) forgetState(id string) {
	c.stateLock.Lock()
	defer c.stateLock.Unlock()
	delete(c.restartStates, id)
}

// restartCount returns how often the supervisor has restarted a container.
func (c *Containerd) restartCount(id string) int {
	c.stateLock.Lock()
	defer c.stateLock.Unlock()
	if state, exists := c.restartStates[id]; exists {
		return state.restarts
	}
	return 0
}
