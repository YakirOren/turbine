# Changelog

Changes of this fork (`github.com/dilsonjlrjr/turbine`) on top of the upstream
`github.com/YakirOren/turbine` releases. The module path stays
`github.com/YakirOren/turbine`; consume the fork with a `replace` directive.

## Unreleased (feature/export-recovery): recovery of other executors

### Changed (breaking for `SystemDatabase` implementers)
- `SystemDatabase.ClearQueueAssignment(ctx, workflowID, executorID)` now takes the executor the
  caller saw owning the workflow and only changes a row that is `PENDING` AND owned by that
  executor (atomic). Fixes a race where two recoverers (or a recoverer plus a restarted pod with
  the same ID) re-enqueued the same workflow twice and two workers ran it in parallel. Startup
  recovery passes its own executor ID; `RecoverPending` passes each listed workflow's executor.
- `ClearQueueAssignment` keeps the original `queue_name` (status goes back to `ENQUEUED`, the
  original queue is notified) instead of moving the workflow to `_pt_internal_queue`. The internal
  queue is listened to by every runtime regardless of its `listen` filter, so a recovered workflow
  could be claimed by a runtime that does not serve its queue (for example one without the client
  the workflow needs). It falls back to the internal queue only when `queue_name` is empty. This
  changes the startup recovery too: recovered queued workflows now return to their own queue.
- `RecoverPending` honors cancellation of the caller's context during list/clear (combined with the
  runtime's context), and a workflow that fails to start is logged and skipped instead of aborting
  the loop and discarding the handles already collected.

### Added
- `(*Runtime).RecoverPending(ctx, executorIDs ...string) ([]Handle[any], error)`: resumes the
  `PENDING` workflows of executors that are gone, using the same logic as the startup recovery
  (queued workflows go back to `ENQUEUED`, workflows without a queue are re-executed locally).
  Ignores the runtime's own executor ID, empty and repeated IDs; with no ID left it resumes nothing
  (it never means "all executors"). Returns the new exported `ErrNotLaunched` before `Launch` and
  after `Shutdown`. Queued workflows are safe against concurrent callers (the clear is an atomic
  conditional update); workflows without a queue are not guarded by the `SystemDatabase` contract,
  so serialize callers. Startup behavior is unchanged.

## Unreleased (feature/base-v0.4.0): fork rebased on upstream v0.4.0

Base: upstream `v0.4.0` (`f3f2c02`). Upstream brings durable `Sleep`, `SleepUntil` and a `Recv` that
survives restarts, with the breaking signature `Recv[R](ctx, topic, timeout) (R, bool, error)`
(`ok == false` with a nil error is a timeout; a message sent as nil is received with `ok == true`).

### Removed
- `SystemDatabase.RecvStep`, `RecvStepInput`, `RecvStepName` and `RecvTimeoutStepName` (former
  `feature/durable-recv`). Upstream v0.4.0 gives the same guarantee: the message is consumed and the
  recv step checkpointed in one transaction, a replay returns the checkpoint without touching the
  mailbox, and a timeout is checkpointed too. The `DurableRecv` conformance group was ported to the
  upstream design and passes against the built-in SQLite.
- The `(R, error)` signature of `Recv` kept by `feature/durable-recv`. Callers move to
  `msg, ok, err := turbine.Recv[T](...)` and treat `!ok` as the timeout.

### Changed (exported `SystemDatabase` contract)
- `Recv` takes `RecvInput.FunctionID` and is the durable wait itself: it records the `pt.recv` step
  start once (so a resumed wait only waits the time left), completes the step with the consumed
  message in the same transaction, and checkpoints a timeout as an empty output. See the godoc in
  `sysdb.go`.
- `Send` stores a nil message as the JSON literal `null`.
- New methods: `RecordOperationEnd` (Sleep stretches its step to the wake-up time) and
  `ReleaseRecoveryAttempt` (a run interrupted by shutdown does not count toward the dead letter
  queue). External implementations (PostgreSQL in turbine-adapter) must add both.
- `sysdbtest`: new groups `DurableRecv`, `StepEnd` and `RecoveryAttempts`; the `Messaging` tests now
  insert the workflow first and use one step id per receive.

### Added (dashboard)
- `dashboard.Mount(app, rt, opts...)` takes options; existing calls compile unchanged.
- `dashboard.WithOIDC(dashboard.OIDC{...})`: login through RH-SSO 7.x or Keycloak 17+ (Authorization
  Code + PKCE in the SPA), token validated by JWKS on every request, viewer roles read and operator
  roles write, every write audited (`sub`, `preferred_username`, route, workflow id). Password login
  of `_superusers` is disabled and only the routes the dashboard uses are reachable. Without the
  option nothing changes.
- `dashboard.WithBasePath(dashboard.BasePath{Path: "/turbine"})`: the whole dashboard (SPA,
  `/api/pt`, PocketBase API and realtime) under a public prefix, stripped by the fork when served by
  `apis.Serve`, or by the proxy with `ProxyStripsPrefix: true`.
- The SPA reads its runtime config from `<meta name="turbine-config">` and a `<base href>` injected
  into `index.html`, so one UI build serves any base path and both login modes.

### Upgrade notes
- In-flight workflows: the step numbering after a `Recv` differs between `feature/durable-recv` and
  this base. Drain or cancel `PENDING` workflows before upgrading.
- Columns used by the new methods already exist in the turbine-adapter PostgreSQL schema; no
  migration is needed for them.

### Kept from the fork (re-applied on v0.4.0)
- Exported `SystemDatabase` and `Config.SystemDatabase` to inject an implementation (nil = built-in
  SQLite), with the `sysdbtest` conformance suite.
- `QueryWorkflows`, `CountWorkflows`, `ListKV` and `DeleteWorkflow`; execution state is never read
  from the PocketBase `pt_*` tables outside the built-in SQLite implementation.
- Dashboard: workflows and KV served from the system database (`/api/pt/workflows`, `/api/pt/kv`)
  and read by the UI through the turbine REST data provider.
