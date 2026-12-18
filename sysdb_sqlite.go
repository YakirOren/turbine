package turbine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const (
	ptInternalQueueName = "_pt_internal_queue"
	dbRetryInterval     = 1 * time.Second
)

// Compile-time check that the SQLite implementation satisfies SystemDatabase.
var _ SystemDatabase = (*sqliteSysDB)(nil)

type sqliteSysDB struct {
	app      core.App
	eventBus *eventBus
	logger   *slog.Logger
	launched bool
}

// NewSQLiteSystemDatabase returns the built-in SystemDatabase backed by the
// PocketBase SQLite database of app, whose pt_* collections must already exist
// (run the application migrations first). It is what Runtime uses when
// Config.SystemDatabase is nil, except that it owns a private notification
// bus: when it is used standalone (for example to run a conformance suite),
// waiters are only woken by calls made through the same value.
func NewSQLiteSystemDatabase(app core.App) SystemDatabase {
	return newSQLiteSysDB(app, newEventBus())
}

func newSQLiteSysDB(app core.App, eb *eventBus) *sqliteSysDB {
	return &sqliteSysDB{
		app:      app,
		eventBus: eb,
		logger:   slog.Default().With("service", "sysdb_sqlite"),
	}
}

func (s *sqliteSysDB) Launch(ctx context.Context) {
	s.launched = true
	s.logger.Debug("SQLite system database launched")
}

func (s *sqliteSysDB) Shutdown(ctx context.Context, timeout time.Duration) {
	s.launched = false
	s.logger.Debug("SQLite system database shut down")
}

// derefStr converts a *string to string, returning "" for nil.
// PocketBase TextFields are NOT NULL with default "", so we must never bind nil.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// workflowExists returns nil if the workflow exists, or an ErrWorkflowNotFound if not.
func (s *sqliteSysDB) workflowExists(workflowID string) error {
	var exists string
	err := s.app.DB().Select("id").
		From("pt_workflow_status").
		Where(dbx.HashExp{"id": workflowID}).
		Limit(1).
		Row(&exists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return NewErrWorkflowNotFound(workflowID)
		}
		return fmt.Errorf("failed to check workflow existence: %w", err)
	}
	return nil
}

// isSQLiteUniqueViolation checks if an error is a SQLite UNIQUE constraint violation.
func isSQLiteUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func (s *sqliteSysDB) InsertStatus(ctx context.Context, input InsertStatusInput) (*InsertWorkflowResult, error) {
	attempts := 1
	if input.Status.Status == StatusEnqueued {
		attempts = 0
	}

	updatedAt := time.Now()
	if !input.Status.UpdatedAt.IsZero() {
		updatedAt = input.Status.UpdatedAt
	}

	var deadline int64
	if !input.Status.Deadline.IsZero() {
		deadline = input.Status.Deadline.UnixMilli()
	}

	var timeoutMs int64
	if input.Status.Timeout > 0 {
		timeoutMs = input.Status.Timeout.Round(time.Millisecond).Milliseconds()
	}

	applicationVersion := input.Status.ApplicationVersion

	deduplicationID := input.Status.DeduplicationID
	queuePartitionKey := input.Status.QueuePartitionKey
	parentWorkflowID := input.Status.ParentWorkflowID

	recoveryIncrement := 0
	if input.IncrementAttempts {
		recoveryIncrement = 1
	}

	query := `INSERT INTO pt_workflow_status (
		id, status, name, queue_name,
		executor_id, application_version, application_id,
		created_at_epoch_ms, recovery_attempts, updated_at_epoch_ms,
		workflow_timeout_ms, workflow_deadline_epoch_ms,
		inputs, deduplication_id, priority, queue_partition_key,
		owner_xid, parent_workflow_id, tags, summary
	) VALUES(
		{:id}, {:status}, {:name}, {:queue_name},
		{:executor_id}, {:app_version}, {:app_id},
		{:created_at}, {:attempts}, {:updated_at},
		{:timeout_ms}, {:deadline_ms},
		{:inputs}, {:dedup_id}, {:priority}, {:partition_key},
		{:owner_xid}, {:parent_wf_id}, {:tags}, {:summary}
	)
	ON CONFLICT (id)
	DO UPDATE SET
		recovery_attempts = CASE
			WHEN excluded.status != {:enqueued_status1} THEN pt_workflow_status.recovery_attempts + {:recovery_inc}
			ELSE pt_workflow_status.recovery_attempts
		END,
		updated_at_epoch_ms = excluded.updated_at_epoch_ms,
		executor_id = CASE
			WHEN excluded.status = {:enqueued_status2} THEN pt_workflow_status.executor_id
			ELSE excluded.executor_id
		END
	RETURNING recovery_attempts, status, name, queue_name, workflow_timeout_ms, workflow_deadline_epoch_ms, owner_xid, COALESCE(app_status, ''), COALESCE(app_status_color, ''),
		(SELECT COUNT(*) > 0 FROM pt_operation_outputs WHERE workflow_id = pt_workflow_status.id)`

	var result InsertWorkflowResult
	var timeoutMSResult int64
	var workflowDeadlineEpochMS int64
	var queueNameReturn, ownerXIDReturn string

	ownerXID := ""
	if input.OwnerXID != nil {
		ownerXID = *input.OwnerXID
	}

	inputs := ""
	if input.Status.Input != nil {
		switch v := input.Status.Input.(type) {
		case string:
			inputs = v
		case *string:
			if v != nil {
				inputs = *v
			}
		}
	}

	err := s.app.DB().NewQuery(query).Bind(dbx.Params{
		"id":            input.Status.ID,
		"status":        input.Status.Status,
		"name":          input.Status.Name,
		"queue_name":    input.Status.QueueName,
		"executor_id":   input.Status.ExecutorID,
		"app_version":   applicationVersion,
		"app_id":        input.Status.ApplicationID,
		"created_at":    input.Status.CreatedAt.Round(time.Millisecond).UnixMilli(),
		"attempts":      attempts,
		"updated_at":    updatedAt.UnixMilli(),
		"timeout_ms":    timeoutMs,
		"deadline_ms":   deadline,
		"inputs":        inputs,
		"dedup_id":      deduplicationID,
		"priority":      input.Status.Priority,
		"partition_key": queuePartitionKey,
		"owner_xid":     ownerXID,
		"parent_wf_id":  parentWorkflowID,
		"tags": func() string {
			if len(input.Status.Tags) == 0 {
				return "[]"
			}
			b, _ := json.Marshal(input.Status.Tags)
			return string(b)
		}(),
		"summary":          input.Status.Summary,
		"enqueued_status1": string(StatusEnqueued),
		"enqueued_status2": string(StatusEnqueued),
		"recovery_inc":     recoveryIncrement,
	}).Row(&result.Attempts, &result.Status, &result.Name, &queueNameReturn, &timeoutMSResult, &workflowDeadlineEpochMS, &ownerXIDReturn, &result.AppStatus, &result.AppStatusColor, &result.HasSteps)

	result.OwnerXID = ownerXIDReturn
	if queueNameReturn != "" {
		result.QueueName = &queueNameReturn
	}
	if result.Status == StatusEnqueued && queueNameReturn != "" {
		s.eventBus.Notify("queue::" + queueNameReturn)
	}
	if err != nil {
		if isSQLiteUniqueViolation(err) {
			return nil, NewErrDeduplicated(input.Status.ID, input.Status.QueueName, input.Status.DeduplicationID)
		}
		return nil, fmt.Errorf("failed to insert workflow status: %w", err)
	}

	if timeoutMSResult > 0 {
		result.Timeout = time.Duration(timeoutMSResult) * time.Millisecond
	}
	if workflowDeadlineEpochMS > 0 {
		result.WorkflowDeadline = time.Unix(0, workflowDeadlineEpochMS*int64(time.Millisecond))
	}

	if len(input.Status.Name) > 0 && result.Name != input.Status.Name {
		return nil, NewErrWorkflowConflict(input.Status.ID, fmt.Sprintf("Workflow already exists with a different name: %s, but the provided name is: %s", result.Name, input.Status.Name))
	}
	if len(input.Status.QueueName) > 0 && result.QueueName != nil && input.Status.QueueName != *result.QueueName {
		return nil, NewErrWorkflowConflict(input.Status.ID, fmt.Sprintf("Workflow already exists in a different queue: %s, but the provided queue is: %s", *result.QueueName, input.Status.QueueName))
	}

	if result.Status != StatusSuccess && result.Status != StatusError &&
		input.MaxRetries > 0 && result.Attempts > input.MaxRetries+1 {

		dlqErr := s.app.RunInTransaction(func(txApp core.App) error {
			record, err := txApp.FindRecordById(collectionStatus, input.Status.ID)
			if err != nil {
				return err
			}
			if record.GetString("status") != string(StatusPending) {
				return nil
			}
			record.Set("status", string(StatusMaxRecoveryAttemptsExceeded))
			record.Set("deduplication_id", "")
			record.Set("queue_name", "")
			return txApp.SaveNoValidate(record)
		})
		if dlqErr != nil {
			return nil, fmt.Errorf("failed to update workflow to %s: %w", StatusMaxRecoveryAttemptsExceeded, dlqErr)
		}
		s.eventBus.Notify("workflow::" + input.Status.ID)
		return nil, NewErrDeadLetter(input.Status.ID, input.MaxRetries)
	}

	return &result, nil
}

func (s *sqliteSysDB) ListWorkflows(ctx context.Context, input ListWorkflowsInput) ([]Status, error) {
	cols := []string{
		"id", "status", "name", "executor_id", "created_at_epoch_ms", "updated_at_epoch_ms",
		"application_version", "application_id", "recovery_attempts", "queue_name",
		"workflow_timeout_ms", "workflow_deadline_epoch_ms",
		"deduplication_id", "priority", "queue_partition_key", "forked_from_workflow_id", "parent_workflow_id",
		"app_status", "app_status_color", "tags", "summary",
	}
	if input.LoadInput {
		cols = append(cols, "inputs")
	}

	q := s.app.DB().Select(cols...).From("pt_workflow_status")

	if len(input.Status) > 0 {
		vals := make([]any, len(input.Status))
		for i, s := range input.Status {
			vals[i] = string(s)
		}
		q.AndWhere(dbx.In("status", vals...))
	}
	if len(input.WorkflowName) > 0 {
		vals := make([]any, len(input.WorkflowName))
		for i, n := range input.WorkflowName {
			vals[i] = n
		}
		q.AndWhere(dbx.In("name", vals...))
	}
	if len(input.ExecutorIDs) > 0 {
		vals := make([]any, len(input.ExecutorIDs))
		for i, e := range input.ExecutorIDs {
			vals[i] = e
		}
		q.AndWhere(dbx.In("executor_id", vals...))
	}
	if len(input.ApplicationVersion) > 0 {
		vals := make([]any, len(input.ApplicationVersion))
		for i, v := range input.ApplicationVersion {
			vals[i] = v
		}
		q.AndWhere(dbx.In("application_version", vals...))
	}
	if len(input.WorkflowIDs) > 0 {
		vals := make([]any, len(input.WorkflowIDs))
		for i, id := range input.WorkflowIDs {
			vals[i] = id
		}
		q.AndWhere(dbx.In("id", vals...))
	}
	if input.CreatedBefore != nil {
		q.AndWhere(dbx.NewExp("created_at_epoch_ms <= {:before}", dbx.Params{"before": input.CreatedBefore.UnixMilli()}))
	}
	if input.CreatedAfter != nil {
		q.AndWhere(dbx.NewExp("created_at_epoch_ms >= {:after}", dbx.Params{"after": input.CreatedAfter.UnixMilli()}))
	}

	if input.SortAscending {
		q.OrderBy("created_at_epoch_ms ASC")
	} else {
		q.OrderBy("created_at_epoch_ms DESC")
	}

	if input.Limit > 0 {
		q.Limit(int64(input.Limit))
	}

	rows, err := q.Build().Rows()
	if err != nil {
		return nil, fmt.Errorf("failed to list workflows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var workflows []Status
	for rows.Next() {
		var wf Status
		var createdAtMs, updatedAtMs int64
		var timeoutMs, deadlineMs sql.NullInt64
		var queueName, appVersion, dedupID, partitionKey, forkedFrom, parentWfID sql.NullString
		var appStatus, appStatusColor sql.NullString
		var inputStr sql.NullString
		var tagsStr sql.NullString
		var summary sql.NullString

		scanArgs := []any{
			&wf.ID, &wf.Status, &wf.Name, &wf.ExecutorID,
			&createdAtMs, &updatedAtMs,
			&appVersion, &wf.ApplicationID, &wf.Attempts,
			&queueName, &timeoutMs, &deadlineMs,
			&dedupID, &wf.Priority, &partitionKey, &forkedFrom, &parentWfID,
			&appStatus, &appStatusColor, &tagsStr, &summary,
		}
		if input.LoadInput {
			scanArgs = append(scanArgs, &inputStr)
		}

		if err := rows.Scan(scanArgs...); err != nil {
			return nil, fmt.Errorf("failed to scan workflow row: %w", err)
		}

		wf.CreatedAt = time.Unix(0, createdAtMs*int64(time.Millisecond))
		wf.UpdatedAt = time.Unix(0, updatedAtMs*int64(time.Millisecond))

		if queueName.Valid {
			wf.QueueName = queueName.String
		}
		if appVersion.Valid {
			wf.ApplicationVersion = appVersion.String
		}
		if dedupID.Valid {
			wf.DeduplicationID = dedupID.String
		}
		if partitionKey.Valid {
			wf.QueuePartitionKey = partitionKey.String
		}
		if forkedFrom.Valid {
			wf.ForkedFrom = forkedFrom.String
		}
		if parentWfID.Valid {
			wf.ParentWorkflowID = parentWfID.String
		}
		if appStatus.Valid {
			wf.AppStatus = appStatus.String
		}
		if appStatusColor.Valid {
			wf.AppStatusColor = appStatusColor.String
		}
		if timeoutMs.Valid && timeoutMs.Int64 > 0 {
			wf.Timeout = time.Duration(timeoutMs.Int64) * time.Millisecond
		}
		if deadlineMs.Valid {
			wf.Deadline = time.Unix(0, deadlineMs.Int64*int64(time.Millisecond))
		}
		if input.LoadInput && inputStr.Valid {
			wf.Input = &inputStr.String
		}
		if tagsStr.Valid && tagsStr.String != "" {
			if unmarshalErr := json.Unmarshal([]byte(tagsStr.String), &wf.Tags); unmarshalErr != nil {
				s.app.Logger().Warn("failed to parse workflow tags", "workflow_id", wf.ID, "error", unmarshalErr)
			}
		}
		if summary.Valid {
			wf.Summary = summary.String
		}

		workflows = append(workflows, wf)
	}

	return workflows, rows.Err()
}

func (s *sqliteSysDB) UpdateWorkflowOutcome(ctx context.Context, input UpdateWorkflowOutcomeInput) error {
	var queueName string
	err := s.app.DB().NewQuery(`UPDATE pt_workflow_status
		SET status = {:status}, output = {:output}, error = {:error},
		    updated_at_epoch_ms = {:updated_at}, deduplication_id = ''
		WHERE id = {:id}
		  AND NOT (status = {:cancelled} AND {:status} IN ({:success}, {:err_status}))
		RETURNING COALESCE(queue_name, '')`).Bind(dbx.Params{
		"status":     string(input.Status),
		"output":     derefStr(input.Output),
		"error":      derefStr(input.ErrorMsg),
		"updated_at": time.Now().UnixMilli(),
		"id":         input.WorkflowID,
		"cancelled":  string(StatusCancelled),
		"success":    string(StatusSuccess),
		"err_status": string(StatusError),
	}).Row(&queueName)

	if err != nil {
		// No row matched (e.g. already cancelled). Not an error, just nothing to notify.
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("failed to update workflow status: %w", err)
	}
	s.eventBus.Notify("workflow::" + input.WorkflowID)
	// Wake the queue runner so it re-evaluates concurrency/rate limits and can
	// dequeue more work that was held back while this slot was occupied.
	if queueName != "" {
		s.eventBus.Notify("queue::" + queueName)
	}
	return nil
}

func (s *sqliteSysDB) AwaitWorkflowResult(ctx context.Context, workflowID string, _ time.Duration) (*string, error) {
	key := "workflow::" + workflowID
	ch := s.eventBus.Wait(key)
	defer s.eventBus.Remove(key, ch)

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		var status StatusType
		var outputString, errorStr sql.NullString
		var attempts int

		err := s.app.DB().Select("status", "output", "error", "recovery_attempts").
			From("pt_workflow_status").
			Where(dbx.HashExp{"id": workflowID}).
			Row(&status, &outputString, &errorStr, &attempts)

		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				select {
				case <-ch:
					ch = s.eventBus.Swap(key, ch)
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				continue
			}
			return nil, fmt.Errorf("failed to query workflow status: %w", err)
		}

		var output *string
		if outputString.Valid {
			output = &outputString.String
		}

		switch status {
		case StatusSuccess, StatusError:
			if !errorStr.Valid || errorStr.String == "" {
				return output, nil
			}
			return output, errors.New(errorStr.String)
		case StatusCancelled:
			return output, NewErrAwaitCancelled(workflowID)
		case StatusMaxRecoveryAttemptsExceeded:
			return output, NewErrDeadLetter(workflowID, attempts-2)
		default:
			select {
			case <-ch:
				ch = s.eventBus.Swap(key, ch)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
}

func (s *sqliteSysDB) CancelWorkflow(ctx context.Context, input CancelWorkflowInput) (bool, error) {
	// Read queue_name before clearing it so we can wake the queue runner if the
	// cancellation frees a concurrency/rate slot.
	var priorQueueName string
	_ = s.app.DB().NewQuery(`SELECT COALESCE(queue_name, '') FROM pt_workflow_status WHERE id = {:id}`).
		Bind(dbx.Params{"id": input.WorkflowID}).Row(&priorQueueName)

	result, err := s.app.DB().NewQuery(`UPDATE pt_workflow_status
		SET status = {:status}, updated_at_epoch_ms = {:updated_at},
		    deduplication_id = '', queue_name = ''
		WHERE id = {:id}
		  AND status NOT IN ({:success}, {:error}, {:cancelled})`).Bind(dbx.Params{
		"status":     string(StatusCancelled),
		"updated_at": time.Now().UnixMilli(),
		"id":         input.WorkflowID,
		"success":    string(StatusSuccess),
		"error":      string(StatusError),
		"cancelled":  string(StatusCancelled),
	}).Execute()

	if err != nil {
		return false, fmt.Errorf("failed to update workflow status to CANCELLED: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		// Either doesn't exist or already in a terminal state. Both are fine.
		if err := s.workflowExists(input.WorkflowID); err != nil {
			return false, err
		}
		return false, nil
	}
	s.eventBus.Notify("workflow::" + input.WorkflowID)
	if priorQueueName != "" {
		s.eventBus.Notify("queue::" + priorQueueName)
	}
	return true, nil
}

func (s *sqliteSysDB) ResumeWorkflow(ctx context.Context, input ResumeWorkflowInput) error {
	result, err := s.app.DB().NewQuery(`UPDATE pt_workflow_status
		SET status = {:status}, queue_name = {:queue}, recovery_attempts = 0,
		    workflow_deadline_epoch_ms = 0, deduplication_id = '',
		    updated_at_epoch_ms = {:updated_at}
		WHERE id = {:id}
		  AND status NOT IN ({:success}, {:error})`).Bind(dbx.Params{
		"status":     string(StatusEnqueued),
		"queue":      ptInternalQueueName,
		"updated_at": time.Now().UnixMilli(),
		"id":         input.WorkflowID,
		"success":    string(StatusSuccess),
		"error":      string(StatusError),
	}).Execute()

	if err != nil {
		return fmt.Errorf("failed to update workflow status to ENQUEUED: %w", err)
	}
	rowsAffected, _ := result.RowsAffected()
	if rowsAffected > 0 {
		s.eventBus.Notify("queue::" + ptInternalQueueName)
	}
	if rowsAffected == 0 {
		if err := s.workflowExists(input.WorkflowID); err != nil {
			return err
		}
	}
	return nil
}

func (s *sqliteSysDB) ForkWorkflow(ctx context.Context, input ForkWorkflowInput) (string, error) {
	newID := input.NewWorkflowID
	if newID == "" {
		newID = core.GenerateDefaultRandomId()
	}
	if input.StartStepID < 0 {
		return "", fmt.Errorf("startStepID must be >= 0, got %d", input.StartStepID)
	}

	wfs, err := s.ListWorkflows(ctx, ListWorkflowsInput{
		WorkflowIDs: []string{input.OriginalWorkflowID},
		LoadInput:   true,
	})
	if err != nil {
		return "", err
	}
	if len(wfs) == 0 {
		return "", NewErrWorkflowNotFound(input.OriginalWorkflowID)
	}
	orig := wfs[0]

	// Use a transaction to ensure all fork operations are atomic
	now := time.Now().UnixMilli()
	err = s.app.RunInTransaction(func(txApp core.App) error {
		_, txErr := txApp.DB().NewQuery(`INSERT INTO pt_workflow_status (
			id, status, name, application_version, application_id,
			queue_name, inputs, created_at_epoch_ms, updated_at_epoch_ms,
			recovery_attempts, forked_from_workflow_id
		) VALUES (
			{:id}, {:status}, {:name}, {:app_ver}, {:app_id},
			{:queue}, {:inputs}, {:created_at}, {:updated_at},
			0, {:forked_from}
		)`).Bind(dbx.Params{
			"id":          newID,
			"status":      string(StatusEnqueued),
			"name":        orig.Name,
			"app_ver":     orig.ApplicationVersion,
			"app_id":      orig.ApplicationID,
			"queue":       ptInternalQueueName,
			"inputs":      input.Input,
			"created_at":  now,
			"updated_at":  now,
			"forked_from": input.OriginalWorkflowID,
		}).Execute()
		if txErr != nil {
			return fmt.Errorf("failed to insert forked workflow: %w", txErr)
		}

		if input.StartStepID > 0 {
			_, txErr = txApp.DB().NewQuery(`INSERT INTO pt_operation_outputs
				(id, workflow_id, function_id, output, error, function_name, child_workflow_id, started_at_epoch_ms, ended_at_epoch_ms)
				SELECT {:new_uuid} || '_' || function_id, {:new_id}, function_id, output, error, function_name, child_workflow_id, started_at_epoch_ms, ended_at_epoch_ms
				FROM pt_operation_outputs
				WHERE workflow_id = {:orig_id} AND function_id < {:start_step}`).Bind(dbx.Params{
				"new_uuid":   newID,
				"new_id":     newID,
				"orig_id":    input.OriginalWorkflowID,
				"start_step": input.StartStepID,
			}).Execute()
			if txErr != nil {
				return fmt.Errorf("failed to copy operation outputs: %w", txErr)
			}

			_, txErr = txApp.DB().NewQuery(`INSERT INTO pt_workflow_events_history
				(id, workflow_id, function_id, key, value)
				SELECT {:new_uuid} || '_' || function_id || '_' || key, {:new_id}, function_id, key, value
				FROM pt_workflow_events_history
				WHERE workflow_id = {:orig_id} AND function_id < {:start_step}`).Bind(dbx.Params{
				"new_uuid":   newID,
				"new_id":     newID,
				"orig_id":    input.OriginalWorkflowID,
				"start_step": input.StartStepID,
			}).Execute()
			if txErr != nil {
				return fmt.Errorf("failed to copy workflow events history: %w", txErr)
			}

			_, txErr = txApp.DB().NewQuery(`INSERT INTO pt_workflow_events
				(id, workflow_id, key, value)
				SELECT {:new_uuid} || '_' || h.key, {:new_id}, h.key, h.value
				FROM pt_workflow_events_history h
				WHERE h.workflow_id = {:orig_id} AND h.function_id < {:start_step}
				  AND h.function_id = (
					SELECT MAX(h2.function_id) FROM pt_workflow_events_history h2
					WHERE h2.workflow_id = {:orig_id} AND h2.key = h.key AND h2.function_id < {:start_step}
				  )`).Bind(dbx.Params{
				"new_uuid":   newID,
				"new_id":     newID,
				"orig_id":    input.OriginalWorkflowID,
				"start_step": input.StartStepID,
			}).Execute()
			if txErr != nil {
				return fmt.Errorf("failed to copy latest workflow events: %w", txErr)
			}
		}

		return nil
	})
	if err != nil {
		return "", err
	}

	s.eventBus.Notify("queue::" + ptInternalQueueName)

	return newID, nil
}

func (s *sqliteSysDB) RecordOperationStart(ctx context.Context, input RecordOperationStartInput) error {
	// ON CONFLICT path: a row already exists for this (workflow, function), the
	// previous run crashed mid-step or this is a recovery retry. Clear the
	// prior partial state so checkOperationExecution returns (nil, nil) and
	// the step re-executes.
	_, err := s.app.DB().NewQuery(`INSERT INTO pt_operation_outputs
		(id, workflow_id, function_id, function_name, output, error, started_at_epoch_ms, ended_at_epoch_ms)
		VALUES ({:id}, {:wf_id}, {:func_id}, {:fn_name}, '', '', {:started_at}, 0)
		ON CONFLICT(workflow_id, function_id) DO UPDATE SET
			function_name = excluded.function_name,
			output = '',
			error = '',
			started_at_epoch_ms = excluded.started_at_epoch_ms,
			ended_at_epoch_ms = 0`).Bind(dbx.Params{
		"id":         fmt.Sprintf("%s_%d", input.WorkflowUUID, input.FunctionID),
		"wf_id":      input.WorkflowUUID,
		"func_id":    input.FunctionID,
		"fn_name":    input.FunctionName,
		"started_at": input.StartedAt,
	}).Execute()
	if err != nil {
		return fmt.Errorf("failed to record step start: %w", err)
	}
	return nil
}

func (s *sqliteSysDB) RecordOperationResult(ctx context.Context, input RecordOperationResultInput) error {
	_, err := s.app.DB().NewQuery(`UPDATE pt_operation_outputs SET
			output = {:output},
			error = {:error},
			function_name = {:fn_name},
			started_at_epoch_ms = {:started_at},
			ended_at_epoch_ms = {:ended_at}
		WHERE workflow_id = {:wf_id} AND function_id = {:func_id}`).Bind(dbx.Params{
		"output":     derefStr(input.Output),
		"error":      derefStr(input.ErrorMsg),
		"fn_name":    input.FunctionName,
		"started_at": input.StartedAt,
		"ended_at":   input.EndedAt,
		"wf_id":      input.WorkflowUUID,
		"func_id":    input.FunctionID,
	}).Execute()
	if err != nil {
		return fmt.Errorf("failed to record step result: %w", err)
	}
	return nil
}

// RecordOperationEnd moves a finished step's end time later, used by Sleep so
// the step spans the whole sleep. A wake-up time in the past is ignored.
func (s *sqliteSysDB) RecordOperationEnd(ctx context.Context, workflowUUID string, functionID int, endedAt int64) error {
	_, err := s.app.DB().NewQuery(`UPDATE pt_operation_outputs SET ended_at_epoch_ms = MAX(ended_at_epoch_ms, {:ended_at})
		WHERE workflow_id = {:wf_id} AND function_id = {:func_id} AND ended_at_epoch_ms != 0`).Bind(dbx.Params{
		"ended_at": endedAt,
		"wf_id":    workflowUUID,
		"func_id":  functionID,
	}).Execute()
	if err != nil {
		return fmt.Errorf("failed to record step end: %w", err)
	}
	return nil
}

// ReleaseRecoveryAttempt undoes the attempt counted for a run that shutdown
// interrupted, so restarts don't push a waiting workflow toward the dead
// letter queue.
func (s *sqliteSysDB) ReleaseRecoveryAttempt(ctx context.Context, workflowUUID string) error {
	_, err := s.app.DB().NewQuery(`UPDATE pt_workflow_status
		SET recovery_attempts = MAX(recovery_attempts - 1, 0)
		WHERE id = {:id} AND status = {:pending}`).Bind(dbx.Params{
		"id":      workflowUUID,
		"pending": string(StatusPending),
	}).Execute()
	if err != nil {
		return fmt.Errorf("failed to release recovery attempt: %w", err)
	}
	return nil
}

func (s *sqliteSysDB) CheckOperationExecution(ctx context.Context, input CheckOperationExecutionInput) (*RecordedResult, error) {
	// Check workflow status first
	var workflowStatus StatusType
	err := s.app.DB().Select("status").
		From("pt_workflow_status").
		Where(dbx.HashExp{"id": input.WorkflowUUID}).
		Row(&workflowStatus)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, NewErrWorkflowNotFound(input.WorkflowUUID)
		}
		return nil, fmt.Errorf("failed to get workflow status: %w", err)
	}

	if workflowStatus == StatusCancelled {
		return nil, NewErrCancelled(input.WorkflowUUID)
	}

	// Check operation outputs, only completed rows (ended_at_epoch_ms != 0) are
	// treated as checkpoints. A row with ended_at_epoch_ms == 0 means a previous
	// run started the step but crashed before saving the result, so we re-execute.
	var outputString, errorStr, functionName sql.NullString
	var endedAt sql.NullInt64
	err = s.app.DB().Select("output", "error", "function_name", "ended_at_epoch_ms").
		From("pt_operation_outputs").
		Where(dbx.HashExp{"workflow_id": input.WorkflowUUID, "function_id": input.FunctionID}).
		Row(&outputString, &errorStr, &functionName, &endedAt)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get operation outputs: %w", err)
	}

	if !endedAt.Valid || endedAt.Int64 == 0 {
		return nil, nil
	}

	result := &RecordedResult{}
	if outputString.Valid {
		result.Output = &outputString.String
	}
	if errorStr.Valid && errorStr.String != "" {
		result.ErrorMsg = &errorStr.String
	}
	if functionName.Valid {
		result.FunctionName = &functionName.String
	}
	return result, nil
}

func (s *sqliteSysDB) GetWorkflowSteps(ctx context.Context, input GetWorkflowStepsInput) ([]StepRecord, error) {
	rows, err := s.app.DB().Select("function_id", "function_name", "output", "error", "started_at_epoch_ms", "ended_at_epoch_ms", "child_workflow_id").
		From("pt_operation_outputs").
		Where(dbx.HashExp{"workflow_id": input.WorkflowID}).
		OrderBy("function_id ASC").
		Rows()
	if err != nil {
		return nil, fmt.Errorf("failed to query workflow steps: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var steps []StepRecord
	for rows.Next() {
		step := StepRecord{WorkflowUUID: input.WorkflowID}
		var funcName, output, errStr, childID sql.NullString
		var startedAt, endedAt sql.NullInt64

		if err := rows.Scan(&step.FunctionID, &funcName, &output, &errStr, &startedAt, &endedAt, &childID); err != nil {
			return nil, fmt.Errorf("failed to scan step row: %w", err)
		}

		if funcName.Valid {
			step.FunctionName = funcName.String
		}
		if output.Valid {
			step.Output = &output.String
		}
		if errStr.Valid {
			step.ErrorMsg = &errStr.String
		}
		if startedAt.Valid {
			step.StartedAt = &startedAt.Int64
		}
		if endedAt.Valid {
			step.EndedAt = &endedAt.Int64
		}
		if childID.Valid {
			step.ChildWorkflowID = &childID.String
		}

		steps = append(steps, step)
	}

	return steps, rows.Err()
}

func (s *sqliteSysDB) RecordChildWorkflow(ctx context.Context, input RecordChildWorkflowInput) error {
	_, err := s.app.DB().Insert("pt_operation_outputs", dbx.Params{
		"id":                fmt.Sprintf("%s_%d", input.WorkflowUUID, input.FunctionID),
		"workflow_id":       input.WorkflowUUID,
		"function_id":       input.FunctionID,
		"function_name":     "childWorkflow",
		"child_workflow_id": input.ChildWorkflowID,
		"output":            "",
		"error":             "",
	}).Execute()

	if err != nil {
		if isSQLiteUniqueViolation(err) {
			return fmt.Errorf("child workflow %s already registered for parent %s (step %d)", input.ChildWorkflowID, input.WorkflowUUID, input.FunctionID)
		}
		return fmt.Errorf("failed to record child workflow: %w", err)
	}
	return nil
}

func (s *sqliteSysDB) CheckChildWorkflow(ctx context.Context, workflowUUID string, functionID int) (*string, error) {
	var childID sql.NullString
	err := s.app.DB().Select("child_workflow_id").
		From("pt_operation_outputs").
		Where(dbx.HashExp{"workflow_id": workflowUUID, "function_id": functionID}).
		Row(&childID)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to check child workflow: %w", err)
	}

	if childID.Valid {
		return &childID.String, nil
	}
	return nil, nil
}

func (s *sqliteSysDB) RecordChildGetResult(ctx context.Context, input RecordChildGetResultInput) error {
	_, err := s.app.DB().NewQuery(`INSERT INTO pt_operation_outputs
		(id, workflow_id, function_id, function_name, output, error, child_workflow_id)
		VALUES ({:id}, {:wf_id}, {:func_id}, 'pt.getResult', {:output}, {:error}, {:child_id})
		ON CONFLICT DO NOTHING`).Bind(dbx.Params{
		"id":       fmt.Sprintf("%s_%d", input.WorkflowUUID, input.FunctionID),
		"wf_id":    input.WorkflowUUID,
		"func_id":  input.FunctionID,
		"output":   derefStr(input.Output),
		"error":    derefStr(input.ErrorMsg),
		"child_id": "",
	}).Execute()

	if err != nil {
		return fmt.Errorf("failed to record get result: %w", err)
	}
	return nil
}

func (s *sqliteSysDB) Send(ctx context.Context, input SendInput) error {
	// When called as a workflow step, derive a deterministic row id from
	// (producer_workflow, producer_step) so step replay after crash does not
	// re-insert the message. ON CONFLICT DO NOTHING makes the insert idempotent.
	var msgID string
	if input.ProducerWorkflow != "" {
		msgID = fmt.Sprintf("snd_%s_%d", input.ProducerWorkflow, input.ProducerStepID)
	} else {
		msgID = core.GenerateDefaultRandomId()
	}
	// recv reads an empty message as a timeout, so a nil message is stored
	// as JSON null to be received.
	message := "null"
	if input.Message != nil {
		message = *input.Message
	}
	_, err := s.app.DB().NewQuery(`INSERT INTO pt_notifications
		(id, destination_id, topic, message, created_at_epoch_ms, consumed)
		VALUES ({:id}, {:dest}, {:topic}, {:msg}, {:ts}, FALSE)
		ON CONFLICT (id) DO NOTHING`).Bind(dbx.Params{
		"id":    msgID,
		"dest":  input.DestinationUUID,
		"topic": input.Topic,
		"msg":   message,
		"ts":    time.Now().UnixMilli(),
	}).Execute()

	if err != nil {
		return fmt.Errorf("failed to send notification: %w", err)
	}

	// Signal event bus
	payload := fmt.Sprintf("%s::%s", input.DestinationUUID, input.Topic)
	s.eventBus.Notify(payload)

	return nil
}

// Recv consumes the oldest message for the workflow and topic, waiting up to
// the timeout for one to arrive. The wait is checkpointed as step
// input.FunctionID: the step's start time is kept across recoveries so the
// timeout is durable, and the consumed message is recorded in the same
// transaction that consumes it so a recovered workflow replays it.
func (s *sqliteSysDB) Recv(ctx context.Context, input RecvInput) (*string, error) {
	deadline, err := s.recvDeadline(input)
	if err != nil {
		return nil, err
	}

	payload := fmt.Sprintf("%s::%s", input.WorkflowUUID, input.Topic)
	ch := s.eventBus.Wait(payload)
	defer s.eventBus.Remove(payload, ch)

	message, err := s.consumeMessage(input)
	if err != nil || message != nil {
		return message, err
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, s.recordRecvTimeout(input)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()

	for {
		select {
		case <-ch:
			ch = s.eventBus.Swap(payload, ch)
			message, err := s.consumeMessage(input)
			if err != nil || message != nil {
				return message, err
			}

		case <-timer.C:
			// A message can land right at the deadline with its notification
			// still pending, so check once more before recording the timeout.
			message, err := s.consumeMessage(input)
			if err != nil || message != nil {
				return message, err
			}
			return nil, s.recordRecvTimeout(input)

		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// recvDeadline records the start of the recv step once and returns the
// deadline measured from it, so a recovered wait only waits the time left.
func (s *sqliteSysDB) recvDeadline(input RecvInput) (time.Time, error) {
	// Keep the start of an interrupted recv, but not that of an unfinished
	// row some other step left at this ID.
	_, err := s.app.DB().NewQuery(`INSERT INTO pt_operation_outputs
		(id, workflow_id, function_id, function_name, output, error, started_at_epoch_ms, ended_at_epoch_ms)
		VALUES ({:id}, {:wf_id}, {:func_id}, 'pt.recv', '', '', {:started_at}, 0)
		ON CONFLICT(workflow_id, function_id) DO UPDATE SET
			started_at_epoch_ms = CASE
				WHEN pt_operation_outputs.function_name = 'pt.recv' THEN pt_operation_outputs.started_at_epoch_ms
				ELSE excluded.started_at_epoch_ms
			END,
			function_name = 'pt.recv'`).Bind(dbx.Params{
		"id":         fmt.Sprintf("%s_%d", input.WorkflowUUID, input.FunctionID),
		"wf_id":      input.WorkflowUUID,
		"func_id":    input.FunctionID,
		"started_at": time.Now().UnixMilli(),
	}).Execute()
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to record recv start: %w", err)
	}

	var startedAt int64
	err = s.app.DB().Select("started_at_epoch_ms").
		From("pt_operation_outputs").
		Where(dbx.HashExp{"workflow_id": input.WorkflowUUID, "function_id": input.FunctionID}).
		Row(&startedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to read recv start: %w", err)
	}
	return time.UnixMilli(startedAt).Add(input.Timeout), nil
}

// consumeMessage marks the oldest unconsumed message as consumed and records
// it as the recv step's output in one transaction. Returns nil if there is no
// message. A NULL message is returned as JSON null.
func (s *sqliteSysDB) consumeMessage(input RecvInput) (*string, error) {
	var result *string
	err := s.app.RunInTransaction(func(txApp core.App) error {
		var message sql.NullString
		err := txApp.DB().NewQuery(`
			WITH oldest AS (
				SELECT id, message
				FROM pt_notifications
				WHERE destination_id = {:dest} AND topic = {:topic} AND consumed = FALSE
				ORDER BY created_at_epoch_ms ASC
				LIMIT 1
			)
			UPDATE pt_notifications SET consumed = TRUE
			WHERE id = (SELECT id FROM oldest)
			RETURNING message`).Bind(dbx.Params{
			"dest":  input.WorkflowUUID,
			"topic": input.Topic,
		}).Row(&message)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out := "null"
		if message.Valid {
			out = message.String
		}
		result = &out
		return recordRecvResult(txApp, input, out)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to consume notification: %w", err)
	}
	return result, nil
}

func (s *sqliteSysDB) recordRecvTimeout(input RecvInput) error {
	if err := recordRecvResult(s.app, input, ""); err != nil {
		return fmt.Errorf("failed to record recv timeout: %w", err)
	}
	return nil
}

func recordRecvResult(app core.App, input RecvInput, output string) error {
	_, err := app.DB().NewQuery(`UPDATE pt_operation_outputs SET
			output = {:output},
			ended_at_epoch_ms = {:ended_at}
		WHERE workflow_id = {:wf_id} AND function_id = {:func_id}`).Bind(dbx.Params{
		"output":   output,
		"ended_at": time.Now().UnixMilli(),
		"wf_id":    input.WorkflowUUID,
		"func_id":  input.FunctionID,
	}).Execute()
	return err
}

func (s *sqliteSysDB) SetEvent(ctx context.Context, input SetEventInput) error {
	_, err := s.app.DB().NewQuery(`INSERT INTO pt_workflow_events (id, workflow_id, key, value)
		VALUES ({:id}, {:wf_id}, {:key}, {:value})
		ON CONFLICT (workflow_id, key)
		DO UPDATE SET value = excluded.value`).Bind(dbx.Params{
		"id":    fmt.Sprintf("%s_%s", input.WorkflowUUID, input.Key),
		"wf_id": input.WorkflowUUID,
		"key":   input.Key,
		"value": derefStr(input.Value),
	}).Execute()

	if err != nil {
		return fmt.Errorf("failed to set event: %w", err)
	}

	// Signal event bus
	payload := fmt.Sprintf("%s::%s", input.WorkflowUUID, input.Key)
	s.eventBus.Notify(payload)

	return nil
}

func (s *sqliteSysDB) GetEvent(ctx context.Context, input GetEventInput) (*string, error) {
	var value sql.NullString
	err := s.app.DB().Select("value").
		From("pt_workflow_events").
		Where(dbx.HashExp{"workflow_id": input.TargetWorkflowUUID, "key": input.Key}).
		Row(&value)

	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("failed to get event: %w", err)
	}

	if value.Valid {
		return &value.String, nil
	}

	// Event not found, wait with event bus
	if input.Timeout <= 0 {
		return nil, nil
	}

	payload := fmt.Sprintf("%s::%s", input.TargetWorkflowUUID, input.Key)
	ch := s.eventBus.Wait(payload)
	defer s.eventBus.Remove(payload, ch)

	timer := time.NewTimer(input.Timeout)
	defer timer.Stop()

	for {
		select {
		case <-ch:
			ch = s.eventBus.Swap(payload, ch)

			err = s.app.DB().Select("value").
				From("pt_workflow_events").
				Where(dbx.HashExp{"workflow_id": input.TargetWorkflowUUID, "key": input.Key}).
				Row(&value)

			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("failed to get event: %w", err)
			}
			if value.Valid {
				return &value.String, nil
			}

		case <-timer.C:
			return nil, nil

		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *sqliteSysDB) DequeueWorkflows(ctx context.Context, input DequeueWorkflowsInput) ([]DequeuedWorkflow, error) {
	limit := input.Limit
	if limit <= 0 {
		limit = defaultMaxTasksPerIteration
	}

	hasWorker := input.WorkerConcurrency != nil && *input.WorkerConcurrency > 0
	hasGlobal := input.GlobalConcurrency != nil && *input.GlobalConcurrency > 0
	hasRate := input.RateLimit != nil && input.RateLimit.Limit > 0 && input.RateLimit.Period > 0

	params := dbx.Params{
		"pending":    string(StatusPending),
		"enqueued":   string(StatusEnqueued),
		"executor":   input.ExecutorID,
		"app_ver":    input.AppVersion,
		"updated_at": time.Now().UnixMilli(),
		"base_limit": limit,
	}

	// Build partition filter used by both counts and candidates
	partFilter := ""
	if input.Partitioned && input.PartitionKey != "" {
		partFilter = " AND queue_partition_key = {:part_key}"
		params["part_key"] = input.PartitionKey
	}

	orderBy := "created_at_epoch_ms ASC"
	if input.PriorityEnabled {
		orderBy = "priority ASC, " + orderBy
	}

	if !hasWorker && !hasGlobal && !hasRate {
		// No concurrency/rate constraints, use query builder for a simple dequeue
		sub := s.app.DB().Select("id").
			From("pt_workflow_status").
			Where(dbx.HashExp{"queue_name": input.QueueName, "status": string(StatusEnqueued)})
		if input.Partitioned && input.PartitionKey != "" {
			sub.AndWhere(dbx.HashExp{"queue_partition_key": input.PartitionKey})
		}
		if input.PriorityEnabled {
			sub.OrderBy("priority ASC", "created_at_epoch_ms ASC")
		} else {
			sub.OrderBy("created_at_epoch_ms ASC")
		}
		sub.Limit(int64(limit))

		subQuery := sub.Build()
		for k, v := range subQuery.Params() {
			params[k] = v
		}

		query := fmt.Sprintf(`UPDATE pt_workflow_status
			SET status = {:pending}, executor_id = {:executor},
			    application_version = {:app_ver}, updated_at_epoch_ms = {:updated_at}
			WHERE id IN (%s)
			RETURNING id, queue_name, name, inputs`, subQuery.SQL())

		return s.scanDequeuedWorkflows(s.app.DB().NewQuery(query).Bind(params))
	}

	// Concurrency/rate constraints present, use a single atomic CTE so the
	// counts and the UPDATE share the same write-lock (no TOCTOU race).

	var rateCutoff int64
	if hasRate {
		rateCutoff = time.Now().Add(-input.RateLimit.Period).UnixMilli()
	}
	params["rate_cutoff"] = rateCutoff
	params["queue_name"] = input.QueueName

	// CTE 1: counts, single scan of the queue to compute all constraint counts
	countsCTE := fmt.Sprintf(`counts AS (
		SELECT
			COALESCE(SUM(CASE WHEN status = {:pending} AND executor_id = {:executor} THEN 1 ELSE 0 END), 0) AS worker_running,
			COALESCE(SUM(CASE WHEN status = {:pending} THEN 1 ELSE 0 END), 0) AS global_running,
			COALESCE(SUM(CASE WHEN status != {:enqueued} AND updated_at_epoch_ms >= {:rate_cutoff} THEN 1 ELSE 0 END), 0) AS recent_count
		FROM pt_workflow_status
		WHERE queue_name = {:queue_name}%s
	)`, partFilter)

	// CTE 2: effective_limit, MIN of base limit and each configured constraint
	limitParts := []string{"SELECT {:base_limit} AS lim"}
	if hasWorker {
		params["worker_conc"] = *input.WorkerConcurrency
		limitParts = append(limitParts, "SELECT {:worker_conc} - worker_running FROM counts")
	}
	if hasGlobal {
		params["global_conc"] = *input.GlobalConcurrency
		limitParts = append(limitParts, "SELECT {:global_conc} - global_running FROM counts")
	}
	if hasRate {
		params["rate_max"] = input.RateLimit.Limit
		limitParts = append(limitParts, "SELECT {:rate_max} - recent_count FROM counts")
	}
	effectiveLimitCTE := fmt.Sprintf(
		"effective_limit AS (SELECT MIN(lim) AS lim FROM (%s))",
		strings.Join(limitParts, " UNION ALL "),
	)

	// CTE 3: candidates, rows to dequeue, capped by the effective limit
	candidatesCTE := fmt.Sprintf(`candidates AS (
		SELECT id FROM pt_workflow_status
		WHERE queue_name = {:queue_name} AND status = {:enqueued}%s
		ORDER BY %s
		LIMIT MAX((SELECT lim FROM effective_limit), 0)
	)`, partFilter, orderBy)

	query := fmt.Sprintf(`WITH %s, %s, %s
		UPDATE pt_workflow_status
		SET status = {:pending}, executor_id = {:executor},
		    application_version = {:app_ver}, updated_at_epoch_ms = {:updated_at}
		WHERE id IN (SELECT id FROM candidates)
		RETURNING id, queue_name, name, inputs`,
		countsCTE, effectiveLimitCTE, candidatesCTE,
	)

	return s.scanDequeuedWorkflows(s.app.DB().NewQuery(query).Bind(params))
}

func (s *sqliteSysDB) scanDequeuedWorkflows(q *dbx.Query) ([]DequeuedWorkflow, error) {
	rows, err := q.Rows()
	if err != nil {
		return nil, fmt.Errorf("failed to dequeue workflows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var workflows []DequeuedWorkflow
	for rows.Next() {
		var wf DequeuedWorkflow
		var inputStr sql.NullString
		if err := rows.Scan(&wf.WorkflowID, &wf.QueueName, &wf.Name, &inputStr); err != nil {
			return nil, fmt.Errorf("failed to scan dequeued workflow: %w", err)
		}
		if inputStr.Valid {
			wf.Input = &inputStr.String
		}
		workflows = append(workflows, wf)
	}
	return workflows, nil
}

func (s *sqliteSysDB) ClearQueueAssignment(ctx context.Context, workflowID, executorID string) (bool, error) {
	var changed bool
	queueName := ptInternalQueueName
	err := s.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById(collectionStatus, workflowID)
		if err != nil {
			return err
		}
		if record.GetString("status") != string(StatusPending) || record.GetString("executor_id") != executorID {
			return nil
		}
		if q := record.GetString("queue_name"); q != "" {
			queueName = q
		}
		record.Set("status", string(StatusEnqueued))
		record.Set("queue_name", queueName)
		record.Set("updated_at_epoch_ms", time.Now().UnixMilli())
		if err := txApp.SaveNoValidate(record); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("failed to clear queue assignment: %w", err)
	}

	if changed {
		s.eventBus.Notify("queue::" + queueName)
	}
	return changed, nil
}

func (s *sqliteSysDB) GetQueuePartitions(ctx context.Context, queueName string) ([]string, error) {
	rows, err := s.app.DB().Select("queue_partition_key").
		Distinct(true).
		From("pt_workflow_status").
		Where(dbx.And(
			dbx.HashExp{"queue_name": queueName},
			dbx.NewExp("queue_partition_key IS NOT NULL"),
			dbx.NewExp("queue_partition_key != ''"),
		)).
		Rows()
	if err != nil {
		return nil, fmt.Errorf("failed to get queue partitions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var partitions []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		partitions = append(partitions, key)
	}
	return partitions, rows.Err()
}

func (s *sqliteSysDB) WaitForEnqueue(ctx context.Context, queueName string) chan struct{} {
	return s.eventBus.Wait("queue::" + queueName)
}

func (s *sqliteSysDB) StopWaitForEnqueue(queueName string, ch chan struct{}) {
	s.eventBus.Remove("queue::"+queueName, ch)
}

func (s *sqliteSysDB) UpdateAppStatus(ctx context.Context, input UpdateAppStatusInput) error {
	record, err := s.app.FindRecordById(collectionStatus, input.WorkflowID)
	if err != nil {
		return fmt.Errorf("failed to find workflow status record: %w", err)
	}

	record.Set("app_status", input.AppStatus)
	record.Set("app_status_color", input.AppStatusColor)
	record.Set("updated_at_epoch_ms", time.Now().UnixMilli())

	if err := s.app.SaveNoValidate(record); err != nil {
		return fmt.Errorf("failed to update app status: %w", err)
	}
	return nil
}

func (s *sqliteSysDB) GarbageCollectWorkflows(ctx context.Context, input GarbageCollectInput) error {
	cutoffMs := input.CutoffTime.UnixMilli()

	params := dbx.Params{
		"cutoff":   cutoffMs,
		"pending":  string(StatusPending),
		"enqueued": string(StatusEnqueued),
	}

	const idSubquery = `SELECT id FROM pt_workflow_status
		WHERE created_at_epoch_ms < {:cutoff}
		  AND status NOT IN ({:pending}, {:enqueued})`

	// Related tables reference pt_workflow_status with CascadeDelete, but raw SQL
	// bypasses PocketBase's cascade logic. Delete from related tables first.
	type relatedTable struct {
		name string
		fk   string // foreign key column pointing to pt_workflow_status.id
	}
	related := []relatedTable{
		{collectionOperationOutputs, "workflow_id"},
		{collectionNotifications, "destination_id"},
		{collectionWorkflowEvents, "workflow_id"},
		{collectionWorkflowEventsHist, "workflow_id"},
		{collectionProducts, "workflow_id"},
	}

	var rowsAffected int64
	err := s.app.RunInTransaction(func(txApp core.App) error {
		for _, rel := range related {
			if _, err := txApp.DB().NewQuery(
				fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)", rel.name, rel.fk, idSubquery),
			).Bind(params).Execute(); err != nil {
				return fmt.Errorf("failed to gc %s: %w", rel.name, err)
			}
		}

		result, err := txApp.DB().NewQuery(`DELETE FROM pt_workflow_status
			WHERE created_at_epoch_ms < {:cutoff}
			  AND status NOT IN ({:pending}, {:enqueued})`).Bind(params).Execute()
		if err != nil {
			return fmt.Errorf("failed to gc workflows: %w", err)
		}
		rowsAffected, _ = result.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}

	s.logger.Info("Garbage collected workflows", "cutoff", cutoffMs, "deleted", rowsAffected)
	return nil
}

func (s *sqliteSysDB) DeleteWorkflow(ctx context.Context, input DeleteWorkflowInput) (bool, error) {
	params := dbx.Params{"id": input.WorkflowID}
	var deleted bool
	err := s.app.RunInTransaction(func(txApp core.App) error {
		var status string
		err := txApp.DB().NewQuery(`SELECT status FROM pt_workflow_status WHERE id = {:id}`).Bind(params).Row(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to load workflow: %w", err)
		}
		if StatusType(status) == StatusPending || StatusType(status) == StatusEnqueued {
			return NewErrWorkflowActive(input.WorkflowID)
		}

		// Raw SQL bypasses PocketBase's cascade logic, so delete dependents first.
		for _, rel := range []struct{ name, fk string }{
			{collectionOperationOutputs, "workflow_id"},
			{collectionNotifications, "destination_id"},
			{collectionWorkflowEvents, "workflow_id"},
			{collectionWorkflowEventsHist, "workflow_id"},
			{collectionProducts, "workflow_id"},
		} {
			if _, err := txApp.DB().NewQuery(
				fmt.Sprintf("DELETE FROM %s WHERE %s = {:id}", rel.name, rel.fk),
			).Bind(params).Execute(); err != nil {
				return fmt.Errorf("failed to delete %s of workflow: %w", rel.name, err)
			}
		}
		if _, err := txApp.DB().NewQuery(`DELETE FROM pt_workflow_status WHERE id = {:id}`).Bind(params).Execute(); err != nil {
			return fmt.Errorf("failed to delete workflow: %w", err)
		}
		deleted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return deleted, nil
}

func (s *sqliteSysDB) SetKV(ctx context.Context, input SetKVInput) error {
	// A nil Schema keeps the stored one, "" clears it (NULL).
	var schema any
	if input.Schema != nil && *input.Schema != "" {
		schema = *input.Schema
	}

	_, err := s.app.DB().NewQuery(`INSERT INTO pt_kv (id, key, value, schema, updated_at_epoch_ms)
		VALUES ({:id}, {:key}, {:value}, {:schema}, {:updated_at})
		ON CONFLICT (key)
		DO UPDATE SET value = excluded.value,
			schema = CASE WHEN {:set_schema} THEN excluded.schema ELSE pt_kv.schema END,
			updated_at_epoch_ms = excluded.updated_at_epoch_ms`).Bind(dbx.Params{
		"id":         core.GenerateDefaultRandomId(),
		"key":        input.Key,
		"value":      derefStr(input.Value),
		"schema":     schema,
		"set_schema": input.Schema != nil,
		"updated_at": time.Now().UnixMilli(),
	}).Execute()

	if err != nil {
		return fmt.Errorf("failed to set KV: %w", err)
	}
	return nil
}

func (s *sqliteSysDB) GetKV(ctx context.Context, input GetKVInput) (*string, error) {
	var value sql.NullString
	err := s.app.DB().Select("value").
		From("pt_kv").
		Where(dbx.HashExp{"key": input.Key}).
		Row(&value)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get KV: %w", err)
	}

	if value.Valid {
		return &value.String, nil
	}
	return nil, nil
}

func (s *sqliteSysDB) DeleteKV(ctx context.Context, input DeleteKVInput) error {
	_, err := s.app.DB().Delete("pt_kv", dbx.HashExp{
		"key": input.Key,
	}).Execute()

	if err != nil {
		return fmt.Errorf("failed to delete KV: %w", err)
	}
	return nil
}

// likeEscape escapes the LIKE wildcards of text for use with ESCAPE '\'.
func likeEscape(text string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text)
}

// inValues converts a slice to the variadic form dbx.In expects.
func inValues[T ~string](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}

// tagLikeExp matches workflows whose JSON tags array contains tag as an element.
func tagLikeExp(tag string, n int) dbx.Expression {
	encoded, _ := json.Marshal(tag)
	name := fmt.Sprintf("tag%d", n)
	return dbx.NewExp("tags LIKE {:"+name+"} ESCAPE '\\'", dbx.Params{name: "%" + likeEscape(string(encoded)) + "%"})
}

func clampPage(offset, limit int) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = DefaultQueryLimit
	}
	if limit > MaxQueryLimit {
		limit = MaxQueryLimit
	}
	return offset, limit
}

func (s *sqliteSysDB) QueryWorkflows(ctx context.Context, query WorkflowQuery) (WorkflowPage, error) {
	where := []dbx.Expression{}
	if len(query.IDs) > 0 {
		where = append(where, dbx.In("id", inValues(query.IDs)...))
	}
	if len(query.Statuses) > 0 {
		where = append(where, dbx.In("status", inValues(query.Statuses)...))
	}
	if len(query.Names) > 0 {
		where = append(where, dbx.In("name", inValues(query.Names)...))
	}
	if query.NameContains != "" {
		where = append(where, dbx.NewExp("LOWER(name) LIKE {:name_like} ESCAPE '\\'",
			dbx.Params{"name_like": "%" + likeEscape(strings.ToLower(query.NameContains)) + "%"}))
	}
	if len(query.Tags) > 0 {
		tagExps := make([]dbx.Expression, len(query.Tags))
		for i, tag := range query.Tags {
			tagExps[i] = tagLikeExp(tag, i)
		}
		where = append(where, dbx.Or(tagExps...))
	}
	if query.QueueName != "" {
		where = append(where, dbx.HashExp{"queue_name": query.QueueName})
	}
	if query.ParentWorkflowID != "" {
		where = append(where, dbx.HashExp{"parent_workflow_id": query.ParentWorkflowID})
	}
	if query.CreatedFrom > 0 {
		where = append(where, dbx.NewExp("created_at_epoch_ms >= {:created_from}", dbx.Params{"created_from": query.CreatedFrom}))
	}
	if query.CreatedTo > 0 {
		where = append(where, dbx.NewExp("created_at_epoch_ms < {:created_to}", dbx.Params{"created_to": query.CreatedTo}))
	}

	var total int
	if err := s.app.DB().Select("COUNT(*)").From("pt_workflow_status").
		Where(dbx.And(where...)).Row(&total); err != nil {
		return WorkflowPage{}, fmt.Errorf("failed to count workflows: %w", err)
	}

	sortCol := "created_at_epoch_ms"
	switch query.SortField {
	case WorkflowSortUpdatedAt:
		sortCol = "updated_at_epoch_ms"
	case WorkflowSortName:
		sortCol = "name"
	case WorkflowSortStatus:
		sortCol = "status"
	}
	dir := "ASC"
	if query.SortDesc {
		dir = "DESC"
	}
	offset, limit := clampPage(query.Offset, query.Limit)

	cols := []string{
		"id", "status", "name", "executor_id", "created_at_epoch_ms", "updated_at_epoch_ms",
		"application_version", "application_id", "recovery_attempts", "queue_name",
		"workflow_timeout_ms", "workflow_deadline_epoch_ms",
		"deduplication_id", "priority", "queue_partition_key", "forked_from_workflow_id", "parent_workflow_id",
		"app_status", "app_status_color", "tags", "summary", "error", "owner_xid", "parent_function_id",
	}
	if query.IncludeInput {
		cols = append(cols, "inputs")
	}
	if query.IncludeOutput {
		cols = append(cols, "output")
	}

	rows, err := s.app.DB().Select(cols...).From("pt_workflow_status").
		Where(dbx.And(where...)).
		OrderBy(sortCol+" "+dir, "id ASC").
		Offset(int64(offset)).Limit(int64(limit)).
		Rows()
	if err != nil {
		return WorkflowPage{}, fmt.Errorf("failed to query workflows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := WorkflowPage{Total: total}
	for rows.Next() {
		var wf Status
		var createdAtMs, updatedAtMs int64
		var timeoutMs, deadlineMs, parentFnID sql.NullInt64
		var queueName, appVersion, dedupID, partitionKey, forkedFrom, parentWfID sql.NullString
		var appStatus, appStatusColor, tagsStr, summary, errText, ownerXID sql.NullString
		var inputStr, outputStr sql.NullString

		scanArgs := []any{
			&wf.ID, &wf.Status, &wf.Name, &wf.ExecutorID,
			&createdAtMs, &updatedAtMs,
			&appVersion, &wf.ApplicationID, &wf.Attempts,
			&queueName, &timeoutMs, &deadlineMs,
			&dedupID, &wf.Priority, &partitionKey, &forkedFrom, &parentWfID,
			&appStatus, &appStatusColor, &tagsStr, &summary, &errText, &ownerXID, &parentFnID,
		}
		if query.IncludeInput {
			scanArgs = append(scanArgs, &inputStr)
		}
		if query.IncludeOutput {
			scanArgs = append(scanArgs, &outputStr)
		}
		if err := rows.Scan(scanArgs...); err != nil {
			return WorkflowPage{}, fmt.Errorf("failed to scan workflow row: %w", err)
		}

		wf.CreatedAt = time.UnixMilli(createdAtMs)
		wf.UpdatedAt = time.UnixMilli(updatedAtMs)
		wf.QueueName = queueName.String
		wf.ApplicationVersion = appVersion.String
		wf.DeduplicationID = dedupID.String
		wf.QueuePartitionKey = partitionKey.String
		wf.ForkedFrom = forkedFrom.String
		wf.ParentWorkflowID = parentWfID.String
		wf.AppStatus = appStatus.String
		wf.AppStatusColor = appStatusColor.String
		wf.Summary = summary.String
		wf.OwnerXID = ownerXID.String
		wf.ParentFunctionID = int(parentFnID.Int64)
		if timeoutMs.Valid && timeoutMs.Int64 > 0 {
			wf.Timeout = time.Duration(timeoutMs.Int64) * time.Millisecond
		}
		if deadlineMs.Valid && deadlineMs.Int64 > 0 {
			wf.Deadline = time.UnixMilli(deadlineMs.Int64)
		}
		if errText.Valid && errText.String != "" {
			wf.Error = errors.New(errText.String)
		}
		if inputStr.Valid && inputStr.String != "" {
			wf.Input = &inputStr.String
		}
		if outputStr.Valid && outputStr.String != "" {
			wf.Output = &outputStr.String
		}
		if tagsStr.Valid && tagsStr.String != "" {
			if unmarshalErr := json.Unmarshal([]byte(tagsStr.String), &wf.Tags); unmarshalErr != nil {
				s.app.Logger().Warn("failed to parse workflow tags", "workflow_id", wf.ID, "error", unmarshalErr)
			}
		}
		page.Items = append(page.Items, wf)
	}
	return page, rows.Err()
}

func (s *sqliteSysDB) CountWorkflows(ctx context.Context, input CountWorkflowsInput) ([]WorkflowCount, error) {
	bucketCol := "(0)"
	groupBy := []string{"status"}
	orderBy := []string{"status ASC"}
	if input.BucketMs > 0 {
		bucketCol = fmt.Sprintf("(created_at_epoch_ms / %d) * %d", input.BucketMs, input.BucketMs)
		groupBy = []string{"bucket", "status"}
		orderBy = []string{"bucket ASC", "status ASC"}
	}

	q := s.app.DB().
		Select(bucketCol+" AS bucket", "status", "COUNT(*) AS cnt").
		From("pt_workflow_status").
		GroupBy(groupBy...).
		OrderBy(orderBy...)

	if input.QueueName != "" {
		q.AndWhere(dbx.HashExp{"queue_name": input.QueueName})
	}
	if len(input.Names) > 0 {
		q.AndWhere(dbx.In("name", inValues(input.Names)...))
	}
	if len(input.Statuses) > 0 {
		q.AndWhere(dbx.In("status", inValues(input.Statuses)...))
	}
	if input.Tag != "" {
		q.AndWhere(tagLikeExp(input.Tag, 0))
	}
	if input.CreatedFrom > 0 {
		q.AndWhere(dbx.NewExp("created_at_epoch_ms >= {:created_from}", dbx.Params{"created_from": input.CreatedFrom}))
	}
	if input.CreatedTo > 0 {
		q.AndWhere(dbx.NewExp("created_at_epoch_ms < {:created_to}", dbx.Params{"created_to": input.CreatedTo}))
	}

	var rows []struct {
		Bucket int64  `db:"bucket"`
		Status string `db:"status"`
		Count  int    `db:"cnt"`
	}
	if err := q.All(&rows); err != nil {
		return nil, fmt.Errorf("failed to count workflows: %w", err)
	}

	result := make([]WorkflowCount, len(rows))
	for i, r := range rows {
		result[i] = WorkflowCount{Bucket: r.Bucket, Status: StatusType(r.Status), Count: r.Count}
	}
	return result, nil
}

func (s *sqliteSysDB) ListKV(ctx context.Context, input ListKVInput) (KVPage, error) {
	where := []dbx.Expression{}
	if input.Prefix != "" {
		where = append(where, dbx.NewExp("key LIKE {:prefix} ESCAPE '\\'", dbx.Params{"prefix": likeEscape(input.Prefix) + "%"}))
	}
	if input.Key != "" {
		where = append(where, dbx.HashExp{"key": input.Key})
	}
	if input.ID != "" {
		where = append(where, dbx.HashExp{"id": input.ID})
	}

	var total int
	if err := s.app.DB().Select("COUNT(*)").From("pt_kv").Where(dbx.And(where...)).Row(&total); err != nil {
		return KVPage{}, fmt.Errorf("failed to count KV: %w", err)
	}

	offset, limit := clampPage(input.Offset, input.Limit)
	rows, err := s.app.DB().Select("id", "key", "value", "schema", "updated_at_epoch_ms").From("pt_kv").
		Where(dbx.And(where...)).
		OrderBy("key ASC").
		Offset(int64(offset)).Limit(int64(limit)).
		Rows()
	if err != nil {
		return KVPage{}, fmt.Errorf("failed to list KV: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := KVPage{Total: total}
	for rows.Next() {
		var entry KVEntry
		var value, schema sql.NullString
		var updatedAt sql.NullInt64
		if err := rows.Scan(&entry.ID, &entry.Key, &value, &schema, &updatedAt); err != nil {
			return KVPage{}, fmt.Errorf("failed to scan KV row: %w", err)
		}
		if value.Valid {
			entry.Value = &value.String
		}
		if schema.Valid && schema.String != "" && schema.String != "null" {
			entry.Schema = &schema.String
		}
		entry.UpdatedAt = updatedAt.Int64
		page.Items = append(page.Items, entry)
	}
	return page, rows.Err()
}
