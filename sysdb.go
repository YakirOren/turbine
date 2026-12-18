package turbine

import (
	"context"
	"time"
)

// InternalQueueName is the name of the built-in queue that Turbine uses for
// workflows that are resumed or forked. SystemDatabase implementations must use
// this exact value when the contract below says "the internal queue"
// (ResumeWorkflow, ForkWorkflow, and ClearQueueAssignment only for a row with
// an empty queue_name) and must emit the "queue" notification for it.
const InternalQueueName = ptInternalQueueName

// DefaultDequeueLimit is the batch size DequeueWorkflows must use when
// DequeueWorkflowsInput.Limit is not positive.
const DefaultDequeueLimit = defaultMaxTasksPerIteration

// SystemDatabase persists all workflow execution state: workflow status rows,
// step checkpoints, inter-workflow notifications, workflow events, queue
// state, and the key/value store. It is the storage contract of the engine;
// the built-in implementation is backed by the PocketBase SQLite database, and
// an alternative implementation (for example PostgreSQL) can be injected with
// Config.SystemDatabase.
//
// # General rules
//
//   - Timestamps are Unix epoch milliseconds (int64) when persisted. Inputs
//     that carry time.Time are converted with UnixMilli; values are read back
//     as time.Unix(0, ms*1e6). A stored 0 means "unset" and maps to the zero
//     time.Time / zero time.Duration where a method returns one.
//   - Serialized payloads (workflow inputs, step outputs, messages, event
//     values, KV values) are opaque strings. The runtime JSON-encodes them
//     before calling the database and decodes them after reading; the
//     implementation must store and return them byte for byte and must not
//     interpret them. A nil *string is stored as the empty string, and
//     "no value" is indistinguishable from "" on the persistence side except
//     where a method documents that a missing row is reported as nil.
//   - Error strings of failed workflows/steps are stored as plain text in the
//     error column. An empty error column means "no error".
//   - All methods must be safe for concurrent use by many goroutines. The
//     runtime calls them from workflow goroutines, queue runners and
//     background tasks at the same time.
//   - Methods that wait (AwaitWorkflowResult, Recv, GetEvent) must return
//     promptly with ctx.Err() when ctx is cancelled.
//   - Returned sentinel conditions are *Error values (see the NewErr*
//     constructors in errors.go). The runtime matches them with errors.Is or
//     errors.As on Error.Code, so implementations must return (or wrap with
//     %w) exactly the documented codes. Any other failure is a plain wrapped
//     error and is treated as transient: the runtime retries many calls with
//     backoff.
//
// # Change notification
//
// Several methods wake up in-process waiters when state changes (see
// WaitForEnqueue, AwaitWorkflowResult, Recv, GetEvent). The built-in
// implementation uses an in-memory event bus keyed by strings of the form
// "queue::<queueName>", "workflow::<workflowID>" and
// "<workflowID>::<topicOrEventKey>". A multi-process implementation (for
// example PostgreSQL LISTEN/NOTIFY) must deliver equivalent wake-ups to
// waiters in every process, and must also tolerate missed notifications by
// re-checking the database after registering the waiter (register first,
// then query, then wait) so that no wake-up is lost.
type SystemDatabase interface {
	// Launch is called once from Runtime.Launch, after the PocketBase
	// migrations have run (the pt_* collections exist) and before any other
	// method. Implementations open connections, run their own schema
	// migrations, and start background goroutines here. It has no error
	// return; failures must be logged and surfaced through later calls.
	Launch(ctx context.Context)

	// Shutdown is called once from Runtime.Shutdown after the queue runners
	// and workflows have drained, with the remaining shutdown budget.
	// Implementations must release resources and stop background goroutines,
	// returning within timeout. The runtime does not call any other method
	// afterwards.
	Shutdown(ctx context.Context, timeout time.Duration)

	// InsertStatus creates the workflow row described by input.Status, or, if
	// a row with the same ID already exists, returns the existing row's state
	// (this is how recovery, re-invocation with the same ID and duplicate
	// enqueues are made idempotent). It must execute atomically as a single
	// upsert plus the follow-up checks below.
	//
	// Insert path (no row with Status.ID):
	//   - recovery_attempts starts at 1, except when Status.Status is
	//     StatusEnqueued, in which case it starts at 0.
	//   - created_at is Status.CreatedAt rounded to the millisecond;
	//     updated_at is Status.UpdatedAt, or the current time when zero.
	//   - Status.Deadline is stored as epoch ms (0 when zero);
	//     Status.Timeout as whole milliseconds (0 when not positive).
	//   - Status.Input is a string or *string holding the already-encoded
	//     input (any other type, or nil, is stored as "").
	//   - Tags are stored as a JSON array of strings ("[]" when empty).
	//   - OwnerXID (when non-nil) is stored on the row; it is a random token
	//     the runtime uses to detect which concurrent caller actually created
	//     the row.
	//   - Priority, QueuePartitionKey, DeduplicationID, ParentWorkflowID,
	//     ExecutorID, ApplicationVersion, ApplicationID, Summary, QueueName
	//     are stored as given.
	//
	// Conflict path (row with Status.ID exists): the stored row is kept
	// except that
	//   - updated_at is set to the new updated_at;
	//   - executor_id is overwritten with Status.ExecutorID unless the incoming
	//     Status.Status is StatusEnqueued (then it is left as is);
	//   - recovery_attempts is incremented by one only when
	//     IncrementAttempts is true AND the incoming status is not
	//     StatusEnqueued; otherwise it is left as is.
	// The stored status, name, queue, timeout, deadline and owner are NOT
	// changed by a conflicting insert.
	//
	// The returned InsertWorkflowResult always reflects the row as stored
	// after the upsert (attempts, status, name, queue name (nil when empty),
	// timeout, workflow deadline, owner XID, app status, app status color)
	// and HasSteps reports whether at least one step checkpoint
	// (pt_operation_outputs row) exists for the workflow.
	//
	// Errors:
	//   - A violation of the uniqueness of (queue_name, deduplication_id)
	//     among rows with a non-empty deduplication ID returns
	//     NewErrDeduplicated(id, queueName, deduplicationID). The primary-key
	//     conflict is NOT an error (see the conflict path).
	//   - If Status.Name is non-empty and differs from the stored name, or
	//     Status.QueueName is non-empty and differs from the stored queue
	//     name, returns NewErrWorkflowConflict(id, message).
	//   - Dead letter: if the stored status is neither StatusSuccess nor
	//     StatusError, MaxRetries > 0 and the resulting recovery_attempts is
	//     greater than MaxRetries+1, the row is moved to
	//     StatusMaxRecoveryAttemptsExceeded (only if its current status is
	//     StatusPending; otherwise left untouched), its deduplication_id and
	//     queue_name are cleared, waiters for the workflow are notified, and
	//     NewErrDeadLetter(id, MaxRetries) is returned (with a nil result).
	//
	// Notifications: when the stored status is StatusEnqueued and the stored
	// queue name is non-empty, the "queue" notification for that queue fires
	// (even if one of the errors above is then returned). The dead-letter
	// transition fires the "workflow" notification for the ID.
	InsertStatus(ctx context.Context, input InsertStatusInput) (*InsertWorkflowResult, error)

	// ListWorkflows returns the workflows matching every non-empty filter in
	// input (filters are ANDed; each slice filter is an IN match). Rows are
	// ordered by created_at, newest first unless SortAscending is set, and
	// capped to Limit rows when Limit > 0 (0 means unlimited).
	// CreatedBefore is inclusive (<=) and CreatedAfter is inclusive (>=),
	// both compared as epoch ms. The returned Status values carry: ID,
	// Status, Name, ExecutorID, CreatedAt, UpdatedAt, ApplicationVersion,
	// ApplicationID, Attempts (the recovery_attempts column), QueueName,
	// Timeout, Deadline, DeduplicationID, Priority, QueuePartitionKey,
	// ForkedFrom, ParentWorkflowID, AppStatus, AppStatusColor, Tags (decoded
	// from the JSON array; a decode failure is logged and leaves Tags nil)
	// and Summary. Status.Input is set to a *string with the stored encoded
	// input only when LoadInput is true. Output and Error of Status are never
	// populated by this method. An empty result is a nil slice with a nil
	// error, never ErrWorkflowNotFound.
	ListWorkflows(ctx context.Context, input ListWorkflowsInput) ([]Status, error)

	// QueryWorkflows is the paginated, sortable workflow query used by the
	// dashboard. Every non-empty filter of query is ANDed; see WorkflowQuery
	// for the exact semantics of each filter, the sort order and the Limit
	// defaults. The returned WorkflowPage.Total is the number of rows matching the
	// filters ignoring Offset and Limit, so a client can compute the page
	// count. An offset past the end yields empty Items with the real Total
	// (never an error).
	//
	// Each returned Status carries everything ListWorkflows returns, plus
	// OwnerXID, ParentFunctionID, Error (an error with the stored error text,
	// nil when the error column is empty) and Output (a *string with the
	// stored encoded output, nil when the output is empty). Status.Input is a
	// *string with the stored encoded input, set only when
	// query.IncludeInput is true (and nil when the stored input is empty);
	// Output is likewise only set when query.IncludeOutput is true. Tags is
	// decoded from the JSON array. An empty result is a nil or empty Items
	// slice with a nil error, never ErrWorkflowNotFound.
	QueryWorkflows(ctx context.Context, query WorkflowQuery) (WorkflowPage, error)

	// CountWorkflows returns workflow counts grouped by status and, when
	// input.BucketMs > 0, by creation-time bucket. Only groups with a count
	// above zero are returned, ordered by Bucket ascending and then by Status
	// ascending (string order). Filters are ANDed; see CountWorkflowsInput.
	// With BucketMs == 0 every returned WorkflowCount has Bucket 0, so the
	// result has at most one row per status. No matching workflow yields an
	// empty result and a nil error.
	CountWorkflows(ctx context.Context, input CountWorkflowsInput) ([]WorkflowCount, error)

	// UpdateWorkflowOutcome sets the terminal status (normally StatusSuccess
	// or StatusError) with the encoded Output and ErrorMsg of the workflow,
	// sets updated_at to now and clears deduplication_id (releasing the
	// deduplication slot).
	//
	// The update must be skipped (no error) when the stored status is
	// StatusCancelled and the new status is StatusSuccess or StatusError: a
	// cancelled workflow stays cancelled. A missing workflow is also not an
	// error; nothing is updated. On a successful update it fires the
	// "workflow" notification for the ID and, when the row has a non-empty
	// queue name, the "queue" notification for that queue (a queue slot was
	// freed, so concurrency / rate limits must be re-evaluated). queue_name
	// itself is NOT cleared.
	UpdateWorkflowOutcome(ctx context.Context, input UpdateWorkflowOutcomeInput) error

	// AwaitWorkflowResult blocks until the workflow reaches a terminal status
	// and returns its encoded output. The pollInterval argument is advisory;
	// the built-in implementation ignores it and is purely notification
	// driven, but an implementation without reliable cross-process
	// notifications should also re-poll at that interval.
	//
	// The status is evaluated as follows:
	//   - StatusSuccess or StatusError: returns the stored output (nil when
	//     the column is NULL) and, when the stored error text is non-empty, a
	//     plain errors.New(errorText) (not an *Error); otherwise a nil error.
	//   - StatusCancelled: returns the stored output and
	//     NewErrAwaitCancelled(id).
	//   - StatusMaxRecoveryAttemptsExceeded: returns the stored output and
	//     NewErrDeadLetter(id, recovery_attempts-2).
	//   - Any other status, or the workflow row does not exist yet: waits for
	//     the "workflow" notification and re-checks. A missing workflow is
	//     NOT an error here (it may be created later); the call keeps waiting
	//     until ctx is done.
	// It returns nil and ctx.Err() when ctx is cancelled. Waiters must be
	// registered before the first status read so no completion is missed.
	AwaitWorkflowResult(ctx context.Context, workflowID string, pollInterval time.Duration) (*string, error)

	// CancelWorkflow moves a workflow that is not in a terminal state
	// (StatusSuccess, StatusError, StatusCancelled) to StatusCancelled,
	// updates updated_at and clears both deduplication_id and queue_name. It
	// returns true when the transition happened, and false with a nil error
	// when the workflow exists but was already terminal. Returns
	// NewErrWorkflowNotFound(id) when the workflow does not exist. On a
	// transition it fires the "workflow" notification for the ID and, if the
	// workflow had a queue, the "queue" notification for the previous queue
	// (the slot was freed). Note that StatusMaxRecoveryAttemptsExceeded rows
	// are cancellable.
	CancelWorkflow(ctx context.Context, input CancelWorkflowInput) (bool, error)

	// ResumeWorkflow re-enqueues a workflow on the internal queue
	// (InternalQueueName). Every status except StatusSuccess and StatusError
	// is eligible (so cancelled and dead-lettered workflows are resumed). The
	// row is set to StatusEnqueued, queue_name = InternalQueueName,
	// recovery_attempts = 0, workflow_deadline = 0, deduplication_id = "" and
	// updated_at = now. A terminal success/error workflow is left untouched
	// and returns nil. Returns NewErrWorkflowNotFound(id) when the workflow
	// does not exist. On a transition it fires the "queue" notification for
	// InternalQueueName. ResumeWorkflowInput.ExecutorID and AppVersion are
	// currently unused by the built-in implementation; they are carried for
	// forward compatibility.
	ResumeWorkflow(ctx context.Context, input ResumeWorkflowInput) error

	// ForkWorkflow creates a new workflow as a copy of an existing one and
	// returns its ID. It must run in a single transaction.
	//
	// The new ID is NewWorkflowID, or a freshly generated unique random ID
	// (any collision-safe string; the built-in implementation uses a
	// PocketBase 15-character random ID) when empty. StartStepID must be >= 0
	// or a plain error is returned. The original workflow must exist,
	// otherwise NewErrWorkflowNotFound(OriginalWorkflowID) is returned.
	//
	// The new row has: status StatusEnqueued, queue InternalQueueName, name /
	// application_version / application_id copied from the original,
	// inputs = *Input (the caller supplies the encoded input; nil stores
	// ""), created_at = updated_at = now, recovery_attempts = 0, and
	// forked_from_workflow_id = OriginalWorkflowID. Timeout, deadline, tags,
	// priority, partition key, dedup ID, executor, parent and summary are
	// NOT copied.
	//
	// When StartStepID > 0, step state strictly before that step is copied:
	//   - every pt_operation_outputs row with function_id < StartStepID is
	//     duplicated for the new workflow (all columns including
	//     child_workflow_id and timestamps preserved);
	//   - every pt_workflow_events_history row with function_id <
	//     StartStepID is duplicated;
	//   - pt_workflow_events is rebuilt from that history: for each key, the
	//     value of the row with the highest function_id below StartStepID.
	// Notifications and pending messages are not copied. A plain failing
	// insert (for example NewWorkflowID already exists) is returned as a
	// wrapped error. On success it fires the "queue" notification for
	// InternalQueueName.
	ForkWorkflow(ctx context.Context, input ForkWorkflowInput) (string, error)

	// RecordChildWorkflow records, as step (WorkflowUUID, FunctionID), that
	// the parent started the child workflow ChildWorkflowID. The step row has
	// function_name "childWorkflow" and empty output/error, with no
	// started/ended timestamps. If a row already exists for that
	// (workflow, function_id) a plain error is returned (it is not a
	// sentinel). Use CheckChildWorkflow to detect a prior registration first.
	RecordChildWorkflow(ctx context.Context, input RecordChildWorkflowInput) error

	// CheckChildWorkflow returns the child workflow ID previously recorded
	// for step (workflowUUID, functionID), or nil (and a nil error) when no
	// row exists or the row has no child workflow ID.
	CheckChildWorkflow(ctx context.Context, workflowUUID string, functionID int) (*string, error)

	// RecordChildGetResult checkpoints the result a parent obtained when
	// waiting on a child workflow, as step (WorkflowUUID, FunctionID) with
	// function_name "pt.getResult". It is idempotent: if a row already
	// exists for that (workflow, function_id) the call does nothing and
	// returns nil (insert-or-ignore, existing data is not overwritten).
	RecordChildGetResult(ctx context.Context, input RecordChildGetResultInput) error

	// RecordOperationStart marks a step as started. It inserts a step row for
	// (WorkflowUUID, FunctionID) with the given function name and StartedAt
	// (epoch ms), empty output and error, and ended_at = 0. If a row already
	// exists (crash during a previous attempt, or a recovery re-run) it is
	// reset in place: function_name and started_at are overwritten, output
	// and error are cleared and ended_at is set back to 0, so that
	// CheckOperationExecution reports the step as not yet executed. The
	// unique key is (workflow_id, function_id).
	RecordOperationStart(ctx context.Context, input RecordOperationStartInput) error

	// RecordOperationResult completes a step started with RecordOperationStart:
	// it updates the row for (WorkflowUUID, FunctionID) with Output, ErrorMsg,
	// FunctionName, StartedAt and EndedAt (epoch ms; EndedAt must be non-zero
	// for the step to count as a checkpoint). It is a pure UPDATE; if no row
	// exists nothing happens and no error is returned.
	RecordOperationResult(ctx context.Context, input RecordOperationResultInput) error

	// CheckOperationExecution looks up the checkpoint of a step so the runtime
	// can replay it instead of re-executing it. Behavior:
	//   - the workflow does not exist: NewErrWorkflowNotFound(id);
	//   - the workflow status is StatusCancelled: NewErrCancelled(id). This is
	//     how a running workflow learns it was cancelled, so it is checked on
	//     every step, before the step lookup;
	//   - no row for (WorkflowUUID, FunctionID), or the row exists but
	//     ended_at is NULL/0 (started but never completed): returns
	//     (nil, nil), meaning "execute the step";
	//   - otherwise a RecordedResult with Output (non-nil when stored, may be
	//     the empty string), ErrorMsg (nil when the stored error is empty) and
	//     FunctionName (non-nil when stored).
	CheckOperationExecution(ctx context.Context, input CheckOperationExecutionInput) (*RecordedResult, error)

	// RecordOperationEnd moves the end time of a completed step later, so a
	// step can span work done after its checkpoint (Sleep stretches its step
	// to the wake-up time). It sets ended_at = max(ended_at, endedAt) on the
	// row (workflowUUID, functionID) only when ended_at is non-zero: a step
	// that is not completed is left alone, and an endedAt earlier than the
	// stored one is ignored. No row is not an error.
	RecordOperationEnd(ctx context.Context, workflowUUID string, functionID int, endedAt int64) error

	// ReleaseRecoveryAttempt undoes the recovery attempt counted for a run
	// that shutdown interrupted: recovery_attempts = max(recovery_attempts-1,
	// 0) on the workflow, only while its status is StatusPending. Restarts
	// then never push a waiting workflow toward the dead letter queue. An
	// unknown workflow or one in another status is left alone, no error.
	ReleaseRecoveryAttempt(ctx context.Context, workflowUUID string) error

	// GetWorkflowSteps returns all step rows (completed or not) of a workflow
	// ordered by FunctionID ascending. Output and ErrorMsg are non-nil when
	// the column is non-NULL (they may be empty strings; an empty ErrorMsg
	// means no error), StartedAt/EndedAt are non-nil when non-NULL (0 means
	// unset). An unknown workflow yields an empty result, not an error.
	GetWorkflowSteps(ctx context.Context, input GetWorkflowStepsInput) ([]StepRecord, error)

	// Send appends a message to the mailbox of workflow DestinationUUID on
	// Topic, unconsumed, with created_at = now. It does not verify that the
	// destination workflow exists. A nil Message is stored as the JSON
	// literal "null": Recv reports an empty output as a timeout, so a message
	// must never be stored empty.
	//
	// Idempotency: when ProducerWorkflow is non-empty, the message row ID is
	// derived deterministically from (ProducerWorkflow, ProducerStepID) (the
	// built-in implementation uses "snd_<workflow>_<step>"), and a second
	// Send with the same key is silently ignored (insert-or-ignore). This
	// makes a replayed step not deliver twice. When ProducerWorkflow is
	// empty a random unique ID is used and every call delivers.
	//
	// After the insert it fires the "<DestinationUUID>::<Topic>" notification
	// (also on a duplicate, which is harmless).
	Send(ctx context.Context, input SendInput) error

	// Recv is the durable wait behind turbine.Recv, checkpointed as step
	// (WorkflowUUID, FunctionID). The runtime calls it only after
	// CheckOperationExecution found no completed checkpoint for that step.
	//
	// 1. Step start: it upserts the step row with function_name "pt.recv",
	//    empty output and error, ended_at = 0. When a row for the step
	//    already exists with function_name "pt.recv" (an interrupted recv)
	//    its started_at is kept; otherwise started_at = now. The deadline is
	//    started_at + Timeout, so a recovered wait only waits the time left
	//    and a wait resumed after its deadline times out at once.
	// 2. It consumes the oldest unconsumed message for (WorkflowUUID, Topic),
	//    ordered by created_at ascending. Marking the message consumed and
	//    completing the step row (output = message, ended_at = now) happen
	//    in ONE transaction, so a crash can neither lose the message nor
	//    deliver it twice. The select-and-mark must be atomic against other
	//    receivers (FOR UPDATE SKIP LOCKED or equivalent). A NULL message is
	//    returned and recorded as "null". Consumed messages are kept (flagged
	//    consumed) until garbage collected.
	// 3. No message: it blocks until one arrives (woken by the
	//    "<WorkflowUUID>::<Topic>" notification, re-querying each time; the
	//    waiter must be registered before the first query), or the deadline
	//    passes, or ctx is done. At the deadline it tries to consume once
	//    more, then completes the step row with an EMPTY output (ended_at =
	//    now) and returns (nil, nil): an empty output is how a timeout is
	//    checkpointed. A Timeout <= 0 checks once and records the timeout
	//    the same way.
	// 4. ctx done: returns (nil, ctx.Err()) and leaves the step row
	//    uncompleted (ended_at = 0), so the wait resumes on recovery.
	//
	// A non-nil result is always a received message.
	Recv(ctx context.Context, input RecvInput) (*string, error)

	// SetEvent upserts the event value for (WorkflowUUID, Key): last write
	// wins, exactly one row per (workflow, key). Value is stored as ""
	// when nil. After the write it fires the "<WorkflowUUID>::<Key>"
	// notification. Note: the event history table (pt_workflow_events_history)
	// is not written by this method in the built-in implementation; it is only
	// copied by ForkWorkflow and deleted by GarbageCollectWorkflows.
	SetEvent(ctx context.Context, input SetEventInput) error

	// GetEvent returns the current value of event (TargetWorkflowUUID, Key).
	// When the event exists it returns a non-nil pointer immediately (the
	// value may be ""). When it does not exist: with Timeout <= 0 returns
	// (nil, nil); with Timeout > 0 it blocks until the event is set (woken by
	// the "<TargetWorkflowUUID>::<Key>" notification), the timeout elapses
	// ((nil, nil)) or ctx is done ((nil, ctx.Err())). It never returns
	// ErrWorkflowNotFound for an unknown workflow.
	GetEvent(ctx context.Context, input GetEventInput) (*string, error)

	// DequeueWorkflows atomically claims up to Limit ENQUEUED workflows of
	// QueueName for the calling executor and returns them. A claimed row is
	// updated to StatusPending, executor_id = ExecutorID,
	// application_version = AppVersion, updated_at = now. The claim must be
	// atomic with respect to the counting below: two executors must never
	// claim the same row nor jointly exceed a limit (the built-in
	// implementation relies on a single statement under SQLite's database
	// write lock; PostgreSQL implementations should use a transaction with
	// SELECT ... FOR UPDATE SKIP LOCKED on the candidate rows and a lock or
	// SERIALIZABLE isolation on the counting).
	//
	// Candidate rows are those with queue_name = QueueName and status
	// StatusEnqueued, restricted to queue_partition_key = PartitionKey when
	// Partitioned is true and PartitionKey is non-empty (counts below are
	// restricted the same way). Candidates are ordered by priority ascending
	// then created_at ascending when PriorityEnabled (lower number = higher
	// priority), otherwise by created_at ascending only.
	//
	// The effective number of rows claimed is the minimum of:
	//   - Limit (DefaultDequeueLimit when Limit <= 0);
	//   - when WorkerConcurrency != nil && > 0: WorkerConcurrency minus the
	//     number of rows in the queue (and partition) with status
	//     StatusPending and executor_id = ExecutorID;
	//   - when GlobalConcurrency != nil && > 0: GlobalConcurrency minus the
	//     number of rows in the queue (and partition) with status
	//     StatusPending (any executor);
	//   - when RateLimit != nil with Limit > 0 and Period > 0: RateLimit.Limit
	//     minus the number of rows in the queue (and partition) whose status
	//     is anything except StatusEnqueued and whose updated_at >= now -
	//     RateLimit.Period.
	// A result of zero or less claims nothing (never a negative LIMIT).
	//
	// Each returned DequeuedWorkflow carries the workflow ID, queue name,
	// workflow name and the stored encoded input (nil only when NULL). The
	// order of the returned slice is not significant. An empty result is a
	// nil slice and a nil error. It does not fire notifications.
	DequeueWorkflows(ctx context.Context, input DequeueWorkflowsInput) ([]DequeuedWorkflow, error)

	// ClearQueueAssignment is used by recovery for workflows found PENDING
	// that belong to a queue: it puts a workflow whose current status is
	// StatusPending AND whose executor_id equals executorID back to
	// StatusEnqueued and sets updated_at = now. The queue_name is preserved,
	// so only runtimes that serve the original queue can claim the workflow
	// again (a queue may be served by a subset of the runtimes, for example
	// because only they hold a required client); it falls back to
	// InternalQueueName only when the stored queue_name is empty. executor_id
	// is left untouched: the next dequeue overwrites it.
	//
	// executorID is the executor the caller saw owning the workflow when it
	// listed it. The condition makes the clear safe against concurrent
	// callers: once a first caller re-enqueued the workflow and another
	// executor dequeued it, a late second caller (still holding the stale
	// executor) changes nothing, so the workflow never runs twice.
	//
	// It returns true when the row was changed and false (nil error) when its
	// status was anything other than StatusPending or its executor_id differs
	// from executorID. A missing workflow returns a non-nil wrapped error. On
	// a change it fires the "queue" notification for the row's resulting
	// queue_name. The check and the update must be atomic.
	ClearQueueAssignment(ctx context.Context, workflowID, executorID string) (bool, error)

	// GetQueuePartitions returns the distinct, non-empty queue_partition_key
	// values among all workflow rows (any status) whose queue_name equals
	// queueName. The result order is unspecified; nil when there are none.
	GetQueuePartitions(ctx context.Context, queueName string) ([]string, error)

	// WaitForEnqueue registers a waiter for new work on queueName and returns
	// a channel (buffered, capacity 1) that receives a value, without
	// blocking the notifier, when the "queue::<queueName>" notification
	// fires. A notification wakes every waiter registered at that moment and
	// the registration is single-shot: after a signal the waiter is removed
	// and the caller must call WaitForEnqueue again. The channel is never
	// closed. IMPORTANT: the queue runner does not poll. Each queue goroutine
	// runs one dequeue iteration, then calls WaitForEnqueue and sleeps until
	// the channel fires or the runtime drains, so this notification is the
	// only thing that wakes a queue. Because the waiter is registered after
	// the iteration, a notification fired in between is lost in the built-in
	// implementation; an implementation that can do better (for example by
	// also firing the channel on a timer, or on an external NOTIFY) is
	// allowed to and encouraged to. The notification is fired by InsertStatus
	// (enqueued rows), UpdateWorkflowOutcome and CancelWorkflow (freed slot),
	// ResumeWorkflow, ForkWorkflow and ClearQueueAssignment. For a
	// multi-process deployment the notification must reach waiters in all
	// processes (workflows can be enqueued by any process).
	WaitForEnqueue(ctx context.Context, queueName string) chan struct{}

	// StopWaitForEnqueue unregisters a channel returned by WaitForEnqueue
	// that has not fired yet. It must be safe to call after the channel
	// already fired and with a channel that is unknown.
	StopWaitForEnqueue(queueName string, ch chan struct{})

	// UpdateAppStatus sets the user-visible application status text and color
	// of the workflow and bumps updated_at to now. Returns a wrapped error
	// (not a sentinel) when the workflow does not exist. The color is already
	// validated by the runtime.
	UpdateAppStatus(ctx context.Context, input UpdateAppStatusInput) error

	// GarbageCollectWorkflows permanently deletes workflows that were created
	// before CutoffTime (created_at < cutoff in epoch ms, strict) and whose
	// status is neither StatusPending nor StatusEnqueued (that is, SUCCESS,
	// ERROR, CANCELLED and MAX_RECOVERY_ATTEMPTS_EXCEEDED). It must run in a
	// single transaction. Dependent rows are deleted first (manual cascade):
	// pt_operation_outputs (workflow_id), pt_notifications (destination_id),
	// pt_workflow_events (workflow_id), pt_workflow_events_history
	// (workflow_id) and, in the built-in implementation only, pt_products
	// (workflow_id), and then the workflow rows themselves. Deleting zero rows
	// is not an error. An external implementation cannot reach the PocketBase
	// products table: when Config.SystemDatabase is set, Runtime.GarbageCollect
	// prunes the products of workflows that no longer exist after this call.
	GarbageCollectWorkflows(ctx context.Context, input GarbageCollectInput) error

	// DeleteWorkflow permanently deletes one workflow: its status row and all
	// its dependent execution rows (pt_operation_outputs and
	// pt_workflow_events / pt_workflow_events_history of the workflow, and
	// pt_notifications addressed to it), atomically in a single transaction.
	// It returns (true, nil) when the workflow was deleted and (false, nil)
	// when it does not exist. A workflow that is still active (StatusPending
	// or StatusEnqueued) is never deleted: the call returns (false,
	// NewErrWorkflowActive(id)) and the caller must cancel it first. Other
	// workflows (including children that reference it as parent) are left
	// untouched. Only the built-in implementation also deletes the
	// workflow's pt_products rows (like GarbageCollectWorkflows); an external
	// implementation cannot reach the PocketBase products table and
	// Runtime.DeleteWorkflow deletes them through the app instead.
	DeleteWorkflow(ctx context.Context, input DeleteWorkflowInput) (bool, error)

	// SetKV upserts the value for Key (unique key, last write wins), setting
	// updated_at to now. A nil Value is stored as "". An empty key is
	// accepted at this layer (validation is done by the runtime).
	SetKV(ctx context.Context, input SetKVInput) error

	// GetKV returns the stored value for Key, or (nil, nil) when the key does
	// not exist.
	GetKV(ctx context.Context, input GetKVInput) (*string, error)

	// DeleteKV removes Key. Deleting a missing key is not an error.
	DeleteKV(ctx context.Context, input DeleteKVInput) error

	// ListKV returns a page of key/value entries ordered by Key ascending,
	// filtered by the non-empty fields of input (see ListKVInput). Total is
	// the number of entries matching the filters ignoring Offset and Limit.
	// An empty store yields empty Items and Total 0, never an error. Each
	// entry's ID is a stable, unique identifier of the row that stays the same
	// across SetKV overwrites of the same key.
	ListKV(ctx context.Context, input ListKVInput) (KVPage, error)
}

// InsertWorkflowResult is the state of a workflow row as stored after
// SystemDatabase.InsertStatus.
type InsertWorkflowResult struct {
	// Attempts is the stored recovery_attempts counter after the upsert.
	Attempts int
	// Status is the stored (not the requested) status.
	Status StatusType
	// Name is the stored workflow name.
	Name string
	// QueueName is the stored queue name, nil when the workflow is not queued.
	QueueName *string
	// Timeout is the stored workflow timeout; 0 when none.
	Timeout time.Duration
	// WorkflowDeadline is the stored deadline; zero time when none.
	WorkflowDeadline time.Time
	// OwnerXID is the stored owner token (see InsertStatusInput.OwnerXID).
	OwnerXID string
	// AppStatus and AppStatusColor are the stored application status values.
	AppStatus      string
	AppStatusColor string
	// HasSteps reports whether any step checkpoint exists for the workflow.
	HasSteps bool
}

// InsertStatusInput is the input of SystemDatabase.InsertStatus.
type InsertStatusInput struct {
	// Status is the workflow row to insert. Input, when set, is an
	// already-encoded string or *string.
	Status Status
	// MaxRetries is the maximum recovery attempts before dead-lettering;
	// 0 disables the dead-letter check.
	MaxRetries int
	// OwnerXID is an opaque token stored on a newly inserted row.
	OwnerXID *string
	// IncrementAttempts requests that an existing row's attempt counter be
	// incremented (dequeue and recovery paths).
	IncrementAttempts bool
}

// UpdateWorkflowOutcomeInput is the input of SystemDatabase.UpdateWorkflowOutcome.
type UpdateWorkflowOutcomeInput struct {
	WorkflowID string
	Status     StatusType
	// Output is the encoded output; nil stores "".
	Output *string
	// ErrorMsg is the error text; nil stores "".
	ErrorMsg *string
}

// ListWorkflowsInput is the filter of SystemDatabase.ListWorkflows. Empty
// slices and nil pointers mean "no filter".
type ListWorkflowsInput struct {
	Status             []StatusType
	WorkflowName       []string
	ExecutorIDs        []string
	ApplicationVersion []string
	WorkflowIDs        []string
	// Limit caps the number of rows; 0 means unlimited.
	Limit int
	// LoadInput selects whether Status.Input is populated.
	LoadInput bool
	// SortAscending orders by created_at ascending; the default is descending.
	SortAscending bool
	// CreatedBefore is an inclusive upper bound on created_at.
	CreatedBefore *time.Time
	// CreatedAfter is an inclusive lower bound on created_at.
	CreatedAfter *time.Time
}

// CancelWorkflowInput is the input of SystemDatabase.CancelWorkflow.
type CancelWorkflowInput struct {
	WorkflowID string
}

// ResumeWorkflowInput is the input of SystemDatabase.ResumeWorkflow.
type ResumeWorkflowInput struct {
	WorkflowID string
	ExecutorID string
	AppVersion string
}

// ForkWorkflowInput is the input of SystemDatabase.ForkWorkflow.
type ForkWorkflowInput struct {
	OriginalWorkflowID string
	// NewWorkflowID is the ID of the fork; empty asks the database to
	// generate one.
	NewWorkflowID string
	// StartStepID is the first step that is NOT copied (steps with a lower
	// function ID are copied); 0 copies no steps.
	StartStepID int
	// Input is the encoded input of the forked workflow.
	Input *string
}

// RecordChildWorkflowInput is the input of SystemDatabase.RecordChildWorkflow.
type RecordChildWorkflowInput struct {
	WorkflowUUID    string
	FunctionID      int
	ChildWorkflowID string
}

// RecordChildGetResultInput is the input of SystemDatabase.RecordChildGetResult.
type RecordChildGetResultInput struct {
	WorkflowUUID string
	FunctionID   int
	Output       *string
	ErrorMsg     *string
}

// RecordOperationStartInput is the input of SystemDatabase.RecordOperationStart.
type RecordOperationStartInput struct {
	WorkflowUUID string
	FunctionID   int
	FunctionName string
	// StartedAt is the start time in epoch milliseconds.
	StartedAt int64
}

// RecordOperationResultInput is the input of SystemDatabase.RecordOperationResult.
type RecordOperationResultInput struct {
	WorkflowUUID string
	FunctionID   int
	FunctionName string
	Output       *string
	ErrorMsg     *string
	// StartedAt and EndedAt are epoch milliseconds.
	StartedAt int64
	EndedAt   int64
}

// CheckOperationExecutionInput is the input of SystemDatabase.CheckOperationExecution.
type CheckOperationExecutionInput struct {
	WorkflowUUID string
	FunctionID   int
}

// RecordedResult is a completed step checkpoint returned by
// SystemDatabase.CheckOperationExecution.
type RecordedResult struct {
	Output       *string
	ErrorMsg     *string
	FunctionName *string
}

// GetWorkflowStepsInput is the input of SystemDatabase.GetWorkflowSteps.
type GetWorkflowStepsInput struct {
	WorkflowID string
}

// StepRecord is a step row returned by SystemDatabase.GetWorkflowSteps.
type StepRecord struct {
	WorkflowUUID string
	FunctionID   int
	FunctionName string
	Output       *string
	ErrorMsg     *string
	// StartedAt and EndedAt are epoch milliseconds; nil when NULL.
	StartedAt *int64
	EndedAt   *int64
	// ChildWorkflowID is the ID of the child workflow started by the step
	// (see RecordChildWorkflow); nil when NULL, "" when the step is not a
	// child-workflow step.
	ChildWorkflowID *string
}

// SendInput is the input for sending a notification to a workflow.
//
// ProducerWorkflow + ProducerStepID, when ProducerWorkflow is non-empty, form
// an idempotency key so a step that crashes mid-Send and replays on recovery
// does not deliver the message twice. Direct (non-step) Send leaves
// ProducerWorkflow empty and falls back to a random row id, the producer is
// responsible for at-most-once semantics in that case.
type SendInput struct {
	DestinationUUID  string
	Topic            string
	Message          *string
	ProducerWorkflow string
	ProducerStepID   int
}

// RecvInput is the input of SystemDatabase.Recv.
type RecvInput struct {
	WorkflowUUID string
	// FunctionID is the step id the wait is checkpointed under.
	FunctionID int
	Topic      string
	// Timeout is how long to wait for a message; <= 0 does not wait.
	Timeout time.Duration
}

// SetEventInput is the input for setting a workflow event.
type SetEventInput struct {
	WorkflowUUID string
	Key          string
	Value        *string
}

// GetEventInput is the input of SystemDatabase.GetEvent.
type GetEventInput struct {
	TargetWorkflowUUID string
	Key                string
	// Timeout is how long to wait for the event; <= 0 does not wait.
	Timeout time.Duration
}

// DequeueWorkflowsInput is the input of SystemDatabase.DequeueWorkflows.
type DequeueWorkflowsInput struct {
	QueueName  string
	ExecutorID string
	AppVersion string
	// Limit is the batch size; <= 0 means DefaultDequeueLimit.
	Limit int
	// WorkerConcurrency caps PENDING workflows of this executor in the queue.
	WorkerConcurrency *int
	// GlobalConcurrency caps PENDING workflows of all executors in the queue.
	GlobalConcurrency *int
	// PriorityEnabled orders by priority (ascending) before created_at.
	PriorityEnabled bool
	// RateLimit caps workflows started in the last RateLimit.Period.
	RateLimit *RateLimiter
	// Partitioned restricts dequeuing and counting to PartitionKey, if set.
	Partitioned  bool
	PartitionKey string
}

// DequeuedWorkflow is a workflow claimed by SystemDatabase.DequeueWorkflows.
type DequeuedWorkflow struct {
	WorkflowID string
	QueueName  string
	Name       string
	// Input is the stored encoded input; nil when NULL.
	Input *string
}

// UpdateAppStatusInput is the input of SystemDatabase.UpdateAppStatus.
type UpdateAppStatusInput struct {
	WorkflowID     string
	AppStatus      string
	AppStatusColor string
}

// DeleteWorkflowInput is the input of SystemDatabase.DeleteWorkflow.
type DeleteWorkflowInput struct {
	WorkflowID string
}

// GarbageCollectInput is the input of SystemDatabase.GarbageCollectWorkflows.
type GarbageCollectInput struct {
	// CutoffTime: workflows created strictly before it are eligible.
	CutoffTime time.Time
}

// SetKVInput is the input of SystemDatabase.SetKV.
type SetKVInput struct {
	Key   string
	Value *string
	// Schema is an optional JSON Schema document describing Value, used by
	// the dashboard to render a form; it is never validated against Value by
	// the database. nil leaves the stored schema unchanged (a new key then
	// has no schema), a pointer to the empty string removes the stored schema
	// and any other value replaces it.
	Schema *string
}

// GetKVInput is the input of SystemDatabase.GetKV.
type GetKVInput struct {
	Key string
}

// DeleteKVInput is the input of SystemDatabase.DeleteKV.
type DeleteKVInput struct {
	Key string
}

// WorkflowSortField selects the column QueryWorkflows sorts by.
type WorkflowSortField string

// Sort fields accepted by WorkflowQuery.SortField.
const (
	WorkflowSortCreatedAt WorkflowSortField = "created_at"
	WorkflowSortUpdatedAt WorkflowSortField = "updated_at"
	WorkflowSortName      WorkflowSortField = "name"
	WorkflowSortStatus    WorkflowSortField = "status"
)

// Pagination limits of SystemDatabase.QueryWorkflows and ListKV.
const (
	// DefaultQueryLimit is the page size used when a query Limit is 0.
	DefaultQueryLimit = 50
	// MaxQueryLimit is the largest page size; larger Limit values are
	// reduced to it.
	MaxQueryLimit = 500
)

// WorkflowQuery is the filter, sort and pagination of
// SystemDatabase.QueryWorkflows. Empty slices, empty strings and zero values
// mean "no filter". All filters are ANDed.
type WorkflowQuery struct {
	// IDs matches workflows whose ID is any of the values.
	IDs []string
	// Statuses matches workflows whose status is any of the values.
	Statuses []StatusType
	// Names matches workflows whose name equals any of the values.
	Names []string
	// NameContains matches workflows whose name contains the text as a
	// case-insensitive substring. LIKE wildcards in the text are matched
	// literally.
	NameContains string
	// Tags matches workflows having ANY of the tags. Tags are stored as a
	// JSON array string and a tag matches a whole array element, not a
	// substring of one.
	Tags []string
	// QueueName matches workflows enqueued on exactly this queue.
	QueueName string
	// ParentWorkflowID matches the child workflows of this workflow.
	ParentWorkflowID string
	// CreatedFrom and CreatedTo bound created_at in epoch milliseconds: 0
	// means unbounded, CreatedFrom is inclusive (>=) and CreatedTo is
	// exclusive (<).
	CreatedFrom int64
	CreatedTo   int64
	// SortField defaults to WorkflowSortCreatedAt when empty. Rows with equal
	// sort values are ordered by ID ascending so pagination is stable. The
	// order of names and statuses is the database collation order of the
	// strings (binary in the built-in implementation, so upper case sorts
	// before lower case).
	SortField WorkflowSortField
	// SortDesc sorts descending; the default is ascending.
	SortDesc bool
	// Offset is the number of rows to skip; negative values count as 0.
	Offset int
	// Limit is the page size: 0 (or negative) means DefaultQueryLimit and
	// values above MaxQueryLimit are reduced to MaxQueryLimit.
	Limit int
	// IncludeInput selects whether Status.Input is populated.
	IncludeInput bool
	// IncludeOutput selects whether Status.Output is populated.
	IncludeOutput bool
}

// WorkflowPage is the result of SystemDatabase.QueryWorkflows.
type WorkflowPage struct {
	// Items is the requested page, in the requested order.
	Items []Status
	// Total is the number of workflows matching the filters, ignoring Offset
	// and Limit.
	Total int
}

// CountWorkflowsInput is the filter of SystemDatabase.CountWorkflows. Empty
// slices, empty strings and zero values mean "no filter". All filters are
// ANDed.
type CountWorkflowsInput struct {
	// QueueName counts only workflows enqueued on exactly this queue.
	QueueName string
	// Names counts only workflows whose name equals any of the values.
	Names []string
	// Statuses counts only workflows whose status is any of the values.
	Statuses []StatusType
	// Tag counts only workflows having this tag, matched against whole
	// elements of the stored JSON array of tags.
	Tag string
	// CreatedFrom and CreatedTo bound created_at in epoch milliseconds: 0
	// means unbounded, CreatedFrom is inclusive (>=) and CreatedTo is
	// exclusive (<).
	CreatedFrom int64
	CreatedTo   int64
	// BucketMs is the width in milliseconds of the time buckets. A positive
	// value groups workflows by (created_at / BucketMs) * BucketMs (integer
	// division, so buckets are aligned to the Unix epoch). 0 disables
	// bucketing and every WorkflowCount has Bucket 0. Negative values are
	// treated as 0.
	BucketMs int64
}

// WorkflowCount is one group returned by SystemDatabase.CountWorkflows.
type WorkflowCount struct {
	// Bucket is the bucket start in epoch milliseconds, 0 when the query was
	// not bucketed.
	Bucket int64
	Status StatusType
	Count  int
}

// ListKVInput is the filter and pagination of SystemDatabase.ListKV. Empty
// fields mean "no filter"; all filters are ANDed.
type ListKVInput struct {
	// Prefix matches keys that start with the text. LIKE wildcards in the
	// text are matched literally.
	Prefix string
	// Key matches the entry whose key equals the text exactly.
	Key string
	// ID matches the entry with this KVEntry.ID.
	ID string
	// Offset is the number of entries to skip; negative values count as 0.
	Offset int
	// Limit is the page size: 0 (or negative) means DefaultQueryLimit and
	// values above MaxQueryLimit are reduced to MaxQueryLimit.
	Limit int
}

// KVEntry is a key/value row returned by SystemDatabase.ListKV.
type KVEntry struct {
	// ID is the stable identifier of the entry (see SystemDatabase.ListKV).
	ID  string
	Key string
	// Value is the stored encoded value; nil when NULL.
	Value *string
	// Schema is the stored JSON Schema document (see SetKVInput.Schema); nil
	// when the entry has none.
	Schema *string
	// UpdatedAt is the last write time in epoch milliseconds.
	UpdatedAt int64
}

// KVPage is the result of SystemDatabase.ListKV.
type KVPage struct {
	// Items is the requested page ordered by Key ascending.
	Items []KVEntry
	// Total is the number of entries matching the filters, ignoring Offset
	// and Limit.
	Total int
}
