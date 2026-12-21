package worker

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/ent/thread"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/daemon"
	"github.com/agurrrrr/shepherd/internal/db"
)

const (
	// MaxRetries is the maximum number of retry attempts
	MaxRetries = 2
	// RetryDelay is the delay between retries
	RetryDelay = 2 * time.Second
)

// ExecuteOptions contains options for Execute function
type ExecuteOptions struct {
	Timeout    time.Duration
	MaxRetries int
}

// DefaultExecuteOptions returns default execution options. Timeout comes from
// config (task_timeout); 0 means no deadline.
func DefaultExecuteOptions() ExecuteOptions {
	return ExecuteOptions{
		Timeout:    config.GetTaskTimeout(),
		MaxRetries: MaxRetries,
	}
}

// ResetOptions controls optional side-effects of Reset.
type ResetOptions struct {
	// ClearSession clears the session of the thread the sheep's latest task
	// ran in, so that thread's next run starts fresh.
	ClearSession bool
	// ResetCircuit zeroes consecutive_failures (untrips the circuit breaker).
	ResetCircuit bool
}

// ResetResult describes what Reset did.
type ResetResult struct {
	Name                 string
	PreviousStatus       sheep.Status
	NewStatus            sheep.Status
	ClearedSession       bool
	ResetCircuitFailures bool
	AlreadyIdle          bool
	// ClearedOrphanTasks is the number of orphan running DB tasks failed during reset.
	ClearedOrphanTasks int
}

// isLiveForeignOwned reports whether a running task is owned by a different,
// still-alive process. owner_pid==0 and dead PIDs are treated as orphans so
// Reset can clear them rather than leaving concurrency slots eaten (#7646).
func isLiveForeignOwned(ownerPid, selfPid int, alive func(int) bool) bool {
	return ownerPid != 0 && ownerPid != selfPid && alive(ownerPid)
}

// isNonRetryableExecuteError is true for errors that should not be retried
// by Execute's attempt loop (timeouts, cancellation). Used instead of the
// dead ctx.Err() check on context.Background() (#7646).
func isNonRetryableExecuteError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "execution timeout") ||
		strings.Contains(msg, "task was cancelled") ||
		strings.Contains(msg, "context canceled") ||
		strings.Contains(msg, "context cancelled")
}

// Reset returns a sheep stuck in error (or orphaned working) status to idle.
// Safe while the daemon is running: refuses if this process has a live
// in-memory task for the sheep, or if a different live process owns a
// running DB task for it. Orphan running tasks (owner_pid==0 or dead PID)
// are marked failed so they stop eating concurrency counts (#7646).
// Prefer this over raw SQL status updates (#7633).
func Reset(sheepName string, opts ResetOptions) (*ResetResult, error) {
	ctx := context.Background()
	client := db.Client()

	s, err := client.Sheep.Query().
		Where(sheep.Name(sheepName)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("'%s' not found", sheepName)
		}
		return nil, fmt.Errorf("failed to query sheep: %w", err)
	}

	// In-memory task owned by this process.
	if IsTaskRunning(sheepName) {
		return nil, fmt.Errorf("'%s' still has a running task in this process; stop it first", sheepName)
	}

	// Running DB task owned by another live process — do not desync.
	// Orphan running tasks (owner_pid==0 / dead PID / self without in-memory)
	// are failed below so they do not leave concurrency slots locked (#7646).
	selfPID := os.Getpid()
	running, err := client.Task.Query().
		Where(
			task.StatusEQ(task.StatusRunning),
			task.HasSheepWith(sheep.ID(s.ID)),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query running tasks: %w", err)
	}
	var orphans []*ent.Task
	for _, t := range running {
		if isLiveForeignOwned(t.OwnerPid, selfPID, daemon.IsLiveTaskOwner) {
			return nil, fmt.Errorf(
				"'%s' owns running task #%d under live PID %d; refuse to reset",
				sheepName, t.ID, t.OwnerPid,
			)
		}
		orphans = append(orphans, t)
	}

	result := &ResetResult{
		Name:           sheepName,
		PreviousStatus: s.Status,
		NewStatus:      sheep.StatusIdle,
	}

	// Always clear orphans even when sheep is already idle — they still
	// lock concurrency counters independently of sheep status.
	now := time.Now()
	for _, t := range orphans {
		if _, err := client.Task.UpdateOneID(t.ID).
			SetStatus(task.StatusFailed).
			SetError("orphaned running task cleared by sheep reset").
			SetCompletedAt(now).
			Save(ctx); err != nil {
			return nil, fmt.Errorf("failed to clear orphan task #%d: %w", t.ID, err)
		}
		result.ClearedOrphanTasks++
		log.Printf("[worker] cleared orphan running task #%d for sheep %s (owner_pid=%d)", t.ID, sheepName, t.OwnerPid)
	}

	if s.Status == sheep.StatusIdle && !opts.ClearSession && !opts.ResetCircuit {
		result.AlreadyIdle = true
		return result, nil
	}

	if opts.ClearSession {
		if err := clearLastThreadSession(ctx, client, s.ID); err != nil {
			return nil, err
		}
		result.ClearedSession = true
	}
	update := client.Sheep.UpdateOneID(s.ID).SetStatus(sheep.StatusIdle)
	if opts.ResetCircuit {
		update = update.SetConsecutiveFailures(0)
		result.ResetCircuitFailures = true
	}

	if _, err := update.Save(ctx); err != nil {
		return nil, fmt.Errorf("failed to reset sheep: %w", err)
	}
	return result, nil
}

// RecoverStuckSheep recovers sheep that are stuck in working/error status.
// This should be called on startup to clean up after abnormal termination.
//
// It is ownership-aware: a sheep that still owns a genuinely-running task under a
// live, *different* process is left untouched. Without this guard, recovery that
// runs while the real daemon is still alive — a PID-file race in
// daemon.IsRunning(), a redundant launch, or a CLI subcommand that recovers on
// startup — would reset a working sheep to idle even though its task keeps
// running, leaving the dashboard showing that task as "finished" while it is in
// fact still executing (task #6362). RecoverStuckTasks already skips such
// live-owned running tasks the same way; mirroring that here keeps sheep status
// and task status from ever disagreeing into a running-task/idle-sheep desync.
func RecoverStuckSheep() (int, error) {
	ctx := context.Background()
	client := db.Client()
	selfPID := os.Getpid()

	// Collect sheep that own a running task under another live process. These
	// must be preserved — their task is still executing, just not in this process.
	protected := make(map[int]bool)
	running, err := client.Task.Query().
		Where(task.StatusEQ(task.StatusRunning)).
		WithSheep().
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to query running tasks: %w", err)
	}
	for _, t := range running {
		if t.OwnerPid != 0 && t.OwnerPid != selfPID && daemon.IsLiveTaskOwner(t.OwnerPid) && t.Edges.Sheep != nil {
			protected[t.Edges.Sheep.ID] = true
		}
	}

	// Reset working/error sheep to idle, skipping any preserved above.
	stuck, err := client.Sheep.Query().
		Where(
			sheep.Or(
				sheep.StatusEQ(sheep.StatusWorking),
				sheep.StatusEQ(sheep.StatusError),
			),
		).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to query stuck sheep: %w", err)
	}

	count := 0
	for _, s := range stuck {
		if protected[s.ID] {
			continue
		}
		if _, err := client.Sheep.UpdateOneID(s.ID).
			SetStatus(sheep.StatusIdle).
			Save(ctx); err != nil {
			return count, fmt.Errorf("failed to recover sheep status: %w", err)
		}
		count++
	}

	return count, nil
}

// clearLastThreadSession clears the session of the thread the sheep's most
// recent task ran in: that is the session the sheep last resumed or produced.
func clearLastThreadSession(ctx context.Context, client *ent.Client, sheepID int) error {
	last, err := client.Task.Query().
		Where(task.HasSheepWith(sheep.ID(sheepID)), task.HasThread()).
		Order(ent.Desc(task.FieldID)).
		FirstID(ctx)
	if ent.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to find the latest task of the sheep: %w", err)
	}
	if _, err := client.Thread.Update().
		Where(thread.HasTasksWith(task.ID(last))).
		ClearSessionID().
		ClearSessionProvider().
		ClearSessionDir().
		Save(ctx); err != nil {
		return fmt.Errorf("failed to clear thread session: %w", err)
	}
	return nil
}
