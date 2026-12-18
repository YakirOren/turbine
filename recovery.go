package turbine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
)

// logPanic logs a captured panic value with a stack trace and source=system tag.
// Use this when the caller already called recover() and needs the panic value
// for additional handling (e.g. propagating it on a channel).
func logPanic(logger *slog.Logger, r any, msg string, fields ...any) {
	args := make([]any, 0, len(fields)+6)
	args = append(args, fields...)
	args = append(args, "panic", r, "stack", string(debug.Stack()), "source", "system")
	logger.Error(msg, args...)
}

// recoverGoroutine is the standard defer guard for log-only goroutines. Use
// `defer recoverGoroutine(logger, "X goroutine panicked", "k", v)`. Sites that
// need the panic value (workflow main goroutine, DoAsync) inline their own
// recover and pass r to logPanic.
func recoverGoroutine(logger *slog.Logger, msg string, fields ...any) {
	if r := recover(); r != nil {
		logPanic(logger, r, msg, fields...)
	}
}

// ErrNotLaunched is returned by [Runtime.RecoverPending] when the runtime has
// not been launched (or was already shut down).
var ErrNotLaunched = errors.New("turbine: runtime is not launched")

// RecoverPending resumes the PENDING workflows that belong to the given
// executor IDs, which are assumed dead (a crashed pod, a node that went away, a
// scale-down). It is the same recovery [Runtime.Launch] runs for the runtime's
// own executor ID, made callable at run time for other executors.
//
// For a workflow that belongs to a queue, the queue assignment is cleared: the
// workflow goes back to ENQUEUED on its original queue (the queue name is
// kept) and any runtime listening on that queue picks it up. For a workflow without a queue, it is executed again in this runtime
// (and its executor ID becomes this runtime's). Only workflows of this
// runtime's application version are considered. Each resumed attempt counts
// toward the dead letter limit, as in a startup recovery.
//
// The returned handles are the workflows that were resumed. A workflow that
// could not be resumed (for example its function is not registered here, or
// starting it failed) is logged and skipped; the others are still resumed.
//
// The runtime's own executor ID is ignored: its workflows are already running
// here, and resuming them would run them twice. Empty and repeated IDs are
// ignored too. When nothing is left, it returns no handles and a nil error
// (never "all executors"). It returns [ErrNotLaunched] before Launch and after
// Shutdown, and the context error when ctx is done. The recovery stops when
// either ctx or the runtime's own context ends.
//
// Concurrency: for queued workflows the clear is an atomic conditional update
// (the row must be PENDING and still owned by the executor that was listed),
// so two callers resuming the same executor never resume the same queued
// workflow twice, even after another executor dequeued it in between. For workflows without a queue
// there is no such guard in the [SystemDatabase] contract: two runtimes calling
// RecoverPending for the same executor at the same time can both re-execute
// the same workflow. Serialize callers (for example with a database advisory
// lock) or run all recoverable workflows on a queue.
func (rt *Runtime) RecoverPending(ctx context.Context, executorIDs ...string) ([]Handle[any], error) {
	if !rt.launched.Load() {
		return nil, ErrNotLaunched
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	seen := make(map[string]struct{}, len(executorIDs))
	ids := make([]string, 0, len(executorIDs))
	for _, id := range executorIDs {
		if id == "" || id == rt.executorID {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	// Honor both the caller's ctx and the runtime's: cancel when either ends.
	opCtx, cancel := context.WithCancel(rt.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	handles, err := recoverPendingWorkflows(rt, opCtx, ids)
	if err != nil {
		return handles, fmt.Errorf("turbine: failed to recover pending workflows: %w", err)
	}
	if len(handles) > 0 {
		rt.app.Logger().Info("recovered pending workflows of other executors", "count", len(handles), "executor_ids", ids)
	}
	return handles, nil
}

func recoverPendingWorkflows(rt *Runtime, ctx context.Context, executorIDs []string) ([]Handle[any], error) {
	appVersion := []string{}
	if rt.applicationVersion != "" {
		appVersion = []string{rt.applicationVersion}
	}

	pendingWorkflows, err := retryWithResult(ctx, func() ([]Status, error) {
		return rt.systemDB.ListWorkflows(ctx, ListWorkflowsInput{
			Status:             []StatusType{StatusPending},
			ExecutorIDs:        executorIDs,
			ApplicationVersion: appVersion,
			LoadInput:          true,
		})
	}, withRetrierLogger(rt.app.Logger()))
	if err != nil {
		return nil, err
	}

	var handles []Handle[any]

	for _, wf := range pendingWorkflows {
		if wf.QueueName != "" {
			if err := ctx.Err(); err != nil {
				return handles, err
			}
			cleared, err := retryWithResult(ctx, func() (bool, error) {
				return rt.systemDB.ClearQueueAssignment(ctx, wf.ID, wf.ExecutorID)
			}, withRetrierLogger(rt.app.Logger()))
			if err != nil {
				rt.app.Logger().Error("error clearing queue assignment", "workflow_id", wf.ID, "error", err)
				continue
			}
			if cleared {
				handles = append(handles, &workflowPollingHandle[any]{
					baseHandle: baseHandle{workflowID: wf.ID, runtime: rt},
				})
			}
			continue
		}

		wfFQN, ok := rt.workflowCustomNameToFQN.Load(wf.Name)
		if !ok {
			rt.app.Logger().Error("workflow not found in registry for recovery", "workflow_name", wf.Name)
			continue
		}

		registeredAny, exists := rt.workflowRegistry.Load(wfFQN.(string))
		if !exists {
			rt.app.Logger().Error("workflow function not found in registry", "workflow_id", wf.ID, "name", wf.Name)
			continue
		}
		registered := registeredAny.(workflowRegistryEntry)

		opts := []WorkflowOption{
			WithID(wf.ID),
			withIsRecovery(),
		}
		handle, err := registered.wrappedFunction(rt, wf.Input, opts...)
		if err != nil {
			rt.app.Logger().Error("error resuming workflow in recovery", "workflow_id", wf.ID, "name", wf.Name, "error", err)
			continue
		}
		handles = append(handles, handle)
	}

	return handles, nil
}
