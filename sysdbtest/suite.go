// Package sysdbtest is a black-box conformance suite for implementations of
// turbine.SystemDatabase. It only uses the exported interface, so it can run
// against any backend:
//
//	func TestMyDBConformance(t *testing.T) {
//		sysdbtest.RunSuite(t, func(t *testing.T) turbine.SystemDatabase {
//			return newMyDatabase(t) // fresh, empty, migrated database
//		})
//	}
package sysdbtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YakirOren/turbine"
)

// RunSuite runs every conformance test against databases created by newDB.
// newDB must return an empty database that is ready to use, and register any
// cleanup with t.Cleanup. RunSuite calls Launch before each subtest and
// Shutdown after it.
func RunSuite(t *testing.T, newDB func(t *testing.T) turbine.SystemDatabase) {
	t.Helper()
	groups := []struct {
		name  string
		tests map[string]func(*testing.T, turbine.SystemDatabase)
	}{
		{"InsertStatus", insertStatusTests},
		{"Outcome", outcomeTests},
		{"CancelResumeFork", lifecycleTests},
		{"Steps", stepTests},
		{"Messaging", messagingTests},
		{"DurableRecv", durableRecvTests},
		{"StepEnd", stepEndTests},
		{"RecoveryAttempts", recoveryAttemptTests},
		{"Events", eventTests},
		{"Queue", queueTests},
		{"AppStatus", appStatusTests},
		{"GarbageCollect", gcTests},
		{"DeleteWorkflow", deleteTests},
		{"KV", kvTests},
		{"QueryWorkflows", queryTests},
		{"CountWorkflows", countTests},
	}
	for _, g := range groups {
		t.Run(g.name, func(t *testing.T) {
			for name, fn := range g.tests {
				t.Run(name, func(t *testing.T) {
					db := newDB(t)
					db.Launch(context.Background())
					t.Cleanup(func() { db.Shutdown(context.Background(), 5*time.Second) })
					fn(t, db)
				})
			}
		})
	}
}

var ctx = context.Background()

func ptr[T any](v T) *T { return &v }

func hasCode(err error, code turbine.ErrorCode) bool {
	return errors.Is(err, &turbine.Error{Code: code})
}

// status builds a PENDING workflow created now.
func status(id string) turbine.Status {
	now := time.Now()
	return turbine.Status{
		ID:         id,
		Status:     turbine.StatusPending,
		Name:       "wf",
		ExecutorID: "exec-1",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
}

func enqueued(id, queue string) turbine.Status {
	s := status(id)
	s.Status = turbine.StatusEnqueued
	s.QueueName = queue
	return s
}

func insert(t *testing.T, db turbine.SystemDatabase, s turbine.Status) *turbine.InsertWorkflowResult {
	t.Helper()
	res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: s})
	if err != nil {
		t.Fatalf("InsertStatus(%s): %v", s.ID, err)
	}
	return res
}

func get(t *testing.T, db turbine.SystemDatabase, id string) turbine.Status {
	t.Helper()
	page, err := db.QueryWorkflows(ctx, turbine.WorkflowQuery{
		IDs: []string{id}, IncludeInput: true, IncludeOutput: true,
	})
	if err != nil {
		t.Fatalf("QueryWorkflows(%s): %v", id, err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("workflow %s: want 1 row, got %d", id, len(page.Items))
	}
	return page.Items[0]
}

func exists(t *testing.T, db turbine.SystemDatabase, id string) bool {
	t.Helper()
	page, err := db.QueryWorkflows(ctx, turbine.WorkflowQuery{IDs: []string{id}})
	if err != nil {
		t.Fatalf("QueryWorkflows(%s): %v", id, err)
	}
	return len(page.Items) == 1
}

func ids(items []turbine.Status) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func wantIDs(t *testing.T, got []turbine.Status, want ...string) {
	t.Helper()
	if g := ids(got); !slices.Equal(g, want) {
		t.Fatalf("workflow ids = %v, want %v", g, want)
	}
}

func complete(t *testing.T, db turbine.SystemDatabase, id string, st turbine.StatusType, output, errMsg *string) {
	t.Helper()
	if err := db.UpdateWorkflowOutcome(ctx, turbine.UpdateWorkflowOutcomeInput{
		WorkflowID: id, Status: st, Output: output, ErrorMsg: errMsg,
	}); err != nil {
		t.Fatalf("UpdateWorkflowOutcome(%s): %v", id, err)
	}
}

func recordStep(t *testing.T, db turbine.SystemDatabase, wf string, fn int, name string, output *string) {
	t.Helper()
	started := time.Now().UnixMilli()
	if err := db.RecordOperationStart(ctx, turbine.RecordOperationStartInput{
		WorkflowUUID: wf, FunctionID: fn, FunctionName: name, StartedAt: started,
	}); err != nil {
		t.Fatalf("RecordOperationStart: %v", err)
	}
	if err := db.RecordOperationResult(ctx, turbine.RecordOperationResultInput{
		WorkflowUUID: wf, FunctionID: fn, FunctionName: name, Output: output,
		StartedAt: started, EndedAt: started + 5,
	}); err != nil {
		t.Fatalf("RecordOperationResult: %v", err)
	}
}

func dequeue(t *testing.T, db turbine.SystemDatabase, in turbine.DequeueWorkflowsInput) []turbine.DequeuedWorkflow {
	t.Helper()
	if in.ExecutorID == "" {
		in.ExecutorID = "exec-1"
	}
	got, err := db.DequeueWorkflows(ctx, in)
	if err != nil {
		t.Fatalf("DequeueWorkflows: %v", err)
	}
	return got
}

func dequeuedIDs(d []turbine.DequeuedWorkflow) []string {
	out := make([]string, len(d))
	for i, w := range d {
		out[i] = w.WorkflowID
	}
	return out
}

// await runs fn in a goroutine and returns a channel with its completion.
func await(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	return done
}

func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func notDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("%s returned before it should", what)
	case <-time.After(150 * time.Millisecond):
	}
}

var insertStatusTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"insert stores every field": func(t *testing.T, db turbine.SystemDatabase) {
		created := time.Now().Add(-time.Hour).Round(time.Millisecond)
		deadline := time.Now().Add(time.Hour).Round(time.Millisecond)
		s := status("wf-1")
		s.QueueName = "q"
		s.CreatedAt = created
		s.UpdatedAt = created.Add(time.Second)
		s.ApplicationVersion = "v1"
		s.ApplicationID = "app"
		s.Timeout = 1500 * time.Millisecond
		s.Deadline = deadline
		s.DeduplicationID = "dd"
		s.Priority = 7
		s.QueuePartitionKey = "part"
		s.ParentWorkflowID = ""
		s.Tags = []string{"a", "b"}
		s.Summary = "sum"
		s.Input = `{"x":1}`
		res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: s, OwnerXID: ptr("xid-1")})
		if err != nil {
			t.Fatal(err)
		}
		if res.Attempts != 1 || res.Status != turbine.StatusPending || res.Name != "wf" {
			t.Fatalf("result = %+v", res)
		}
		if res.QueueName == nil || *res.QueueName != "q" || res.OwnerXID != "xid-1" || res.HasSteps {
			t.Fatalf("result = %+v", res)
		}
		if res.Timeout != 1500*time.Millisecond || !res.WorkflowDeadline.Equal(deadline) {
			t.Fatalf("timeout/deadline = %v / %v", res.Timeout, res.WorkflowDeadline)
		}

		got := get(t, db, "wf-1")
		if !got.CreatedAt.Equal(created) || !got.UpdatedAt.Equal(created.Add(time.Second)) {
			t.Fatalf("timestamps = %v / %v", got.CreatedAt, got.UpdatedAt)
		}
		if got.ApplicationVersion != "v1" || got.ApplicationID != "app" || got.ExecutorID != "exec-1" ||
			got.QueueName != "q" || got.DeduplicationID != "dd" || got.Priority != 7 ||
			got.QueuePartitionKey != "part" || got.Summary != "sum" || got.OwnerXID != "xid-1" {
			t.Fatalf("stored = %+v", got)
		}
		if !slices.Equal(got.Tags, []string{"a", "b"}) {
			t.Fatalf("tags = %v", got.Tags)
		}
		if in, ok := got.Input.(*string); !ok || in == nil || *in != `{"x":1}` {
			t.Fatalf("input = %#v", got.Input)
		}
	},
	"enqueued rows start at zero attempts": func(t *testing.T, db turbine.SystemDatabase) {
		res := insert(t, db, enqueued("wf-1", "q"))
		if res.Attempts != 0 || res.Status != turbine.StatusEnqueued {
			t.Fatalf("result = %+v", res)
		}
	},
	"input pointer and nil": func(t *testing.T, db turbine.SystemDatabase) {
		s := status("wf-ptr")
		s.Input = ptr(`"in"`)
		insert(t, db, s)
		if in, ok := get(t, db, "wf-ptr").Input.(*string); !ok || *in != `"in"` {
			t.Fatalf("input = %#v", get(t, db, "wf-ptr").Input)
		}
		insert(t, db, status("wf-nil"))
		if got := get(t, db, "wf-nil"); got.Input != nil {
			t.Fatalf("empty input = %#v, want nil", got.Input)
		}
	},
	"upsert keeps stored row": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		again := status("wf-1")
		again.ExecutorID = "exec-2"
		again.Status = turbine.StatusError
		res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: again})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != turbine.StatusPending || res.Attempts != 1 {
			t.Fatalf("result = %+v, stored status and attempts must be kept", res)
		}
		if got := get(t, db, "wf-1"); got.ExecutorID != "exec-2" || got.Status != turbine.StatusPending {
			t.Fatalf("stored = %+v", got)
		}
	},
	"increment attempts": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: status("wf-1"), IncrementAttempts: true})
		if err != nil || res.Attempts != 2 {
			t.Fatalf("attempts = %v, err = %v, want 2", res, err)
		}
		// Incoming ENQUEUED status never increments and never overwrites the executor.
		in := enqueued("wf-1", "")
		in.ExecutorID = "other"
		res, err = db.InsertStatus(ctx, turbine.InsertStatusInput{Status: in, IncrementAttempts: true})
		if err != nil || res.Attempts != 2 {
			t.Fatalf("attempts = %v, err = %v, want 2", res, err)
		}
		if got := get(t, db, "wf-1"); got.ExecutorID != "exec-1" {
			t.Fatalf("executor = %q, want exec-1", got.ExecutorID)
		}
	},
	"conflicting name": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		other := status("wf-1")
		other.Name = "different"
		_, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: other})
		if !hasCode(err, turbine.ErrWorkflowConflict) {
			t.Fatalf("err = %v, want ErrWorkflowConflict", err)
		}
	},
	"conflicting queue": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, enqueued("wf-1", "q1"))
		_, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: enqueued("wf-1", "q2")})
		if !hasCode(err, turbine.ErrWorkflowConflict) {
			t.Fatalf("err = %v, want ErrWorkflowConflict", err)
		}
	},
	"deduplication": func(t *testing.T, db turbine.SystemDatabase) {
		a := enqueued("wf-a", "q")
		a.DeduplicationID = "dd"
		insert(t, db, a)
		b := enqueued("wf-b", "q")
		b.DeduplicationID = "dd"
		_, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: b})
		if !hasCode(err, turbine.ErrDeduplicated) {
			t.Fatalf("err = %v, want ErrDeduplicated", err)
		}
		// Same id on another queue is not a duplicate; empty dedup ids never collide.
		c := enqueued("wf-c", "other")
		c.DeduplicationID = "dd"
		insert(t, db, c)
		insert(t, db, enqueued("wf-d", "q"))
		insert(t, db, enqueued("wf-e", "q"))
	},
	"dead letter": func(t *testing.T, db turbine.SystemDatabase) {
		in := turbine.InsertStatusInput{Status: status("wf-1"), MaxRetries: 1}
		if _, err := db.InsertStatus(ctx, in); err != nil {
			t.Fatal(err)
		}
		in.IncrementAttempts = true
		if res, err := db.InsertStatus(ctx, in); err != nil || res.Attempts != 2 {
			t.Fatalf("second insert: %v, %v", res, err)
		}
		res, err := db.InsertStatus(ctx, in)
		if !hasCode(err, turbine.ErrDeadLetter) || res != nil {
			t.Fatalf("third insert: %v, %v, want ErrDeadLetter", res, err)
		}
		got := get(t, db, "wf-1")
		if got.Status != turbine.StatusMaxRecoveryAttemptsExceeded || got.QueueName != "" || got.DeduplicationID != "" {
			t.Fatalf("stored = %+v", got)
		}
		if _, err := db.AwaitWorkflowResult(ctx, "wf-1", time.Second); !hasCode(err, turbine.ErrDeadLetter) {
			t.Fatalf("await err = %v, want ErrDeadLetter", err)
		}
	},
	"has steps": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		recordStep(t, db, "wf-1", 1, "s", ptr(`1`))
		res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: status("wf-1")})
		if err != nil || !res.HasSteps {
			t.Fatalf("result = %+v, err = %v, want HasSteps", res, err)
		}
	},
	"enqueue notifies queue waiters": func(t *testing.T, db turbine.SystemDatabase) {
		ch := db.WaitForEnqueue(ctx, "q")
		insert(t, db, enqueued("wf-1", "q"))
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("WaitForEnqueue did not fire")
		}
	},
}

var outcomeTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"success stores output": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		complete(t, db, "wf-1", turbine.StatusSuccess, ptr(`{"r":42}`), nil)
		got := get(t, db, "wf-1")
		if got.Status != turbine.StatusSuccess || got.Error != nil {
			t.Fatalf("stored = %+v", got)
		}
		if out, ok := got.Output.(*string); !ok || *out != `{"r":42}` {
			t.Fatalf("output = %#v", got.Output)
		}
		out, err := db.AwaitWorkflowResult(ctx, "wf-1", time.Second)
		if err != nil || out == nil || *out != `{"r":42}` {
			t.Fatalf("await = %v, %v", out, err)
		}
	},
	"error stores message": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		complete(t, db, "wf-1", turbine.StatusError, nil, ptr("boom"))
		got := get(t, db, "wf-1")
		if got.Status != turbine.StatusError || got.Error == nil || got.Error.Error() != "boom" {
			t.Fatalf("stored = %+v", got)
		}
		_, err := db.AwaitWorkflowResult(ctx, "wf-1", time.Second)
		if err == nil || err.Error() != "boom" {
			t.Fatalf("await err = %v, want boom", err)
		}
	},
	"outcome releases deduplication and keeps queue": func(t *testing.T, db turbine.SystemDatabase) {
		a := enqueued("wf-a", "q")
		a.DeduplicationID = "dd"
		insert(t, db, a)
		complete(t, db, "wf-a", turbine.StatusSuccess, ptr(`1`), nil)
		if got := get(t, db, "wf-a"); got.DeduplicationID != "" || got.QueueName != "q" {
			t.Fatalf("stored = %+v", got)
		}
		b := enqueued("wf-b", "q")
		b.DeduplicationID = "dd"
		insert(t, db, b)
	},
	"outcome bumps updated_at": func(t *testing.T, db turbine.SystemDatabase) {
		s := status("wf-1")
		s.UpdatedAt = time.Now().Add(-time.Hour)
		insert(t, db, s)
		complete(t, db, "wf-1", turbine.StatusSuccess, nil, nil)
		if got := get(t, db, "wf-1"); time.Since(got.UpdatedAt) > time.Minute {
			t.Fatalf("updated_at = %v, want about now", got.UpdatedAt)
		}
	},
	"cancelled workflow stays cancelled": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		if changed, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); err != nil || !changed {
			t.Fatalf("cancel = %v, %v", changed, err)
		}
		complete(t, db, "wf-1", turbine.StatusSuccess, ptr(`1`), nil)
		complete(t, db, "wf-1", turbine.StatusError, nil, ptr("late"))
		if got := get(t, db, "wf-1"); got.Status != turbine.StatusCancelled || got.Error != nil {
			t.Fatalf("stored = %+v", got)
		}
	},
	"missing workflow is not an error": func(t *testing.T, db turbine.SystemDatabase) {
		complete(t, db, "nope", turbine.StatusSuccess, nil, nil)
	},
	"outcome notifies queue waiters": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, enqueued("wf-1", "q"))
		ch := db.WaitForEnqueue(ctx, "q")
		complete(t, db, "wf-1", turbine.StatusSuccess, nil, nil)
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("queue waiter not notified")
		}
	},
	"await blocks until outcome": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		var out *string
		var err error
		done := await(func() { out, err = db.AwaitWorkflowResult(ctx, "wf-1", 20*time.Millisecond) })
		notDone(t, done, "AwaitWorkflowResult")
		complete(t, db, "wf-1", turbine.StatusSuccess, ptr(`"ok"`), nil)
		waitDone(t, done, "AwaitWorkflowResult")
		if err != nil || out == nil || *out != `"ok"` {
			t.Fatalf("await = %v, %v", out, err)
		}
	},
	"await waits for a workflow that does not exist yet": func(t *testing.T, db turbine.SystemDatabase) {
		var out *string
		var err error
		done := await(func() { out, err = db.AwaitWorkflowResult(ctx, "later", 20*time.Millisecond) })
		notDone(t, done, "AwaitWorkflowResult")
		insert(t, db, status("later"))
		complete(t, db, "later", turbine.StatusSuccess, ptr(`1`), nil)
		waitDone(t, done, "AwaitWorkflowResult")
		if err != nil || out == nil || *out != `1` {
			t.Fatalf("await = %v, %v", out, err)
		}
	},
	"await cancelled": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		if _, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.AwaitWorkflowResult(ctx, "wf-1", time.Second); !hasCode(err, turbine.ErrAwaitCancelled) {
			t.Fatalf("err = %v, want ErrAwaitCancelled", err)
		}
	},
	"await honors context cancellation": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		c, cancel := context.WithCancel(ctx)
		var out *string
		var err error
		done := await(func() { out, err = db.AwaitWorkflowResult(c, "wf-1", 20*time.Millisecond) })
		notDone(t, done, "AwaitWorkflowResult")
		cancel()
		waitDone(t, done, "AwaitWorkflowResult")
		if out != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("await = %v, %v, want nil, context.Canceled", out, err)
		}
	},
}

var lifecycleTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"cancel clears queue and dedup": func(t *testing.T, db turbine.SystemDatabase) {
		s := enqueued("wf-1", "q")
		s.DeduplicationID = "dd"
		insert(t, db, s)
		changed, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"})
		if err != nil || !changed {
			t.Fatalf("cancel = %v, %v", changed, err)
		}
		got := get(t, db, "wf-1")
		if got.Status != turbine.StatusCancelled || got.QueueName != "" || got.DeduplicationID != "" {
			t.Fatalf("stored = %+v", got)
		}
		again := enqueued("wf-2", "q")
		again.DeduplicationID = "dd"
		insert(t, db, again)
	},
	"cancel terminal and missing": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		complete(t, db, "wf-1", turbine.StatusSuccess, nil, nil)
		if changed, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); err != nil || changed {
			t.Fatalf("cancel success = %v, %v, want false, nil", changed, err)
		}
		if got := get(t, db, "wf-1"); got.Status != turbine.StatusSuccess {
			t.Fatalf("status = %s", got.Status)
		}
		if _, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "nope"}); !hasCode(err, turbine.ErrWorkflowNotFound) {
			t.Fatalf("err = %v, want ErrWorkflowNotFound", err)
		}
	},
	"cancel dead-lettered workflow": func(t *testing.T, db turbine.SystemDatabase) {
		in := turbine.InsertStatusInput{Status: status("wf-1"), MaxRetries: 1, IncrementAttempts: true}
		insert(t, db, status("wf-1"))
		_, _ = db.InsertStatus(ctx, in)
		_, _ = db.InsertStatus(ctx, in)
		if changed, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); err != nil || !changed {
			t.Fatalf("cancel = %v, %v", changed, err)
		}
	},
	"cancel notifies awaiters and queue": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, enqueued("wf-1", "q"))
		ch := db.WaitForEnqueue(ctx, "q")
		var err error
		done := await(func() { _, err = db.AwaitWorkflowResult(ctx, "wf-1", 20*time.Millisecond) })
		notDone(t, done, "AwaitWorkflowResult")
		if _, cerr := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); cerr != nil {
			t.Fatal(cerr)
		}
		waitDone(t, done, "AwaitWorkflowResult")
		if !hasCode(err, turbine.ErrAwaitCancelled) {
			t.Fatalf("await err = %v", err)
		}
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("queue waiter not notified")
		}
	},
	"resume cancelled": func(t *testing.T, db turbine.SystemDatabase) {
		s := enqueued("wf-1", "q")
		s.Deadline = time.Now().Add(time.Hour)
		s.DeduplicationID = "dd"
		insert(t, db, s)
		if _, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); err != nil {
			t.Fatal(err)
		}
		ch := db.WaitForEnqueue(ctx, turbine.InternalQueueName)
		if err := db.ResumeWorkflow(ctx, turbine.ResumeWorkflowInput{WorkflowID: "wf-1", ExecutorID: "exec-1", AppVersion: "v"}); err != nil {
			t.Fatal(err)
		}
		got := get(t, db, "wf-1")
		if got.Status != turbine.StatusEnqueued || got.QueueName != turbine.InternalQueueName ||
			got.Attempts != 0 || got.DeduplicationID != "" || !got.Deadline.IsZero() {
			t.Fatalf("stored = %+v", got)
		}
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("internal queue waiter not notified")
		}
		claimed := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: turbine.InternalQueueName})
		if !slices.Equal(dequeuedIDs(claimed), []string{"wf-1"}) {
			t.Fatalf("dequeued = %v", dequeuedIDs(claimed))
		}
	},
	"resume leaves success and error alone": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-ok"))
		complete(t, db, "wf-ok", turbine.StatusSuccess, nil, nil)
		insert(t, db, status("wf-err"))
		complete(t, db, "wf-err", turbine.StatusError, nil, ptr("x"))
		for id, want := range map[string]turbine.StatusType{"wf-ok": turbine.StatusSuccess, "wf-err": turbine.StatusError} {
			if err := db.ResumeWorkflow(ctx, turbine.ResumeWorkflowInput{WorkflowID: id}); err != nil {
				t.Fatal(err)
			}
			if got := get(t, db, id); got.Status != want {
				t.Fatalf("%s status = %s, want %s", id, got.Status, want)
			}
		}
		if err := db.ResumeWorkflow(ctx, turbine.ResumeWorkflowInput{WorkflowID: "nope"}); !hasCode(err, turbine.ErrWorkflowNotFound) {
			t.Fatalf("err = %v, want ErrWorkflowNotFound", err)
		}
	},
	"fork copies steps and events before the start step": func(t *testing.T, db turbine.SystemDatabase) {
		orig := status("orig")
		orig.ApplicationVersion = "v9"
		orig.ApplicationID = "app9"
		orig.Tags = []string{"t"}
		orig.Priority = 3
		insert(t, db, orig)
		for i := 1; i <= 3; i++ {
			recordStep(t, db, "orig", i, fmt.Sprintf("step-%d", i), ptr(fmt.Sprintf("%d", i)))
		}
		if err := db.RecordChildWorkflow(ctx, turbine.RecordChildWorkflowInput{WorkflowUUID: "orig", FunctionID: 0, ChildWorkflowID: "child-x"}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: "orig", Key: "k", Value: ptr(`"latest"`)}); err != nil {
			t.Fatal(err)
		}

		ch := db.WaitForEnqueue(ctx, turbine.InternalQueueName)
		newID, err := db.ForkWorkflow(ctx, turbine.ForkWorkflowInput{
			OriginalWorkflowID: "orig", NewWorkflowID: "fork-1", StartStepID: 3, Input: ptr(`"new-input"`),
		})
		if err != nil || newID != "fork-1" {
			t.Fatalf("fork = %q, %v", newID, err)
		}
		got := get(t, db, "fork-1")
		if got.Status != turbine.StatusEnqueued || got.QueueName != turbine.InternalQueueName ||
			got.Name != "wf" || got.ApplicationVersion != "v9" || got.ApplicationID != "app9" ||
			got.ForkedFrom != "orig" || got.Attempts != 0 || got.Priority != 0 || len(got.Tags) != 0 {
			t.Fatalf("fork = %+v", got)
		}
		if in, ok := got.Input.(*string); !ok || *in != `"new-input"` {
			t.Fatalf("fork input = %#v", got.Input)
		}
		steps, err := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "fork-1"})
		if err != nil {
			t.Fatal(err)
		}
		var fids []int
		for _, s := range steps {
			fids = append(fids, s.FunctionID)
		}
		if !slices.Equal(fids, []int{0, 1, 2}) {
			t.Fatalf("copied step ids = %v, want [0 1 2]", fids)
		}
		if steps[0].ChildWorkflowID == nil || *steps[0].ChildWorkflowID != "child-x" {
			t.Fatalf("child workflow id not preserved: %+v", steps[0])
		}
		if steps[2].Output == nil || *steps[2].Output != "2" || steps[2].EndedAt == nil || *steps[2].EndedAt == 0 {
			t.Fatalf("step 2 not copied faithfully: %+v", steps[2])
		}
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("internal queue waiter not notified")
		}
	},
	"fork from the beginning copies nothing": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("orig"))
		recordStep(t, db, "orig", 1, "s", ptr(`1`))
		newID, err := db.ForkWorkflow(ctx, turbine.ForkWorkflowInput{OriginalWorkflowID: "orig"})
		if err != nil || newID == "" || newID == "orig" {
			t.Fatalf("fork = %q, %v", newID, err)
		}
		steps, err := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: newID})
		if err != nil || len(steps) != 0 {
			t.Fatalf("steps = %v, %v", steps, err)
		}
		if got := get(t, db, newID); got.Input != nil {
			t.Fatalf("input = %#v, want nil", got.Input)
		}
	},
	"fork errors": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("orig"))
		if _, err := db.ForkWorkflow(ctx, turbine.ForkWorkflowInput{OriginalWorkflowID: "nope"}); !hasCode(err, turbine.ErrWorkflowNotFound) {
			t.Fatalf("err = %v, want ErrWorkflowNotFound", err)
		}
		if _, err := db.ForkWorkflow(ctx, turbine.ForkWorkflowInput{OriginalWorkflowID: "orig", StartStepID: -1}); err == nil {
			t.Fatal("negative StartStepID must fail")
		}
		if _, err := db.ForkWorkflow(ctx, turbine.ForkWorkflowInput{OriginalWorkflowID: "orig", NewWorkflowID: "orig"}); err == nil {
			t.Fatal("existing NewWorkflowID must fail")
		}
	},
}

var stepTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"checkpoint round trip": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		recordStep(t, db, "wf-1", 1, "my-step", ptr(`"out"`))
		res, err := db.CheckOperationExecution(ctx, turbine.CheckOperationExecutionInput{WorkflowUUID: "wf-1", FunctionID: 1})
		if err != nil || res == nil {
			t.Fatalf("check = %v, %v", res, err)
		}
		if res.Output == nil || *res.Output != `"out"` || res.ErrorMsg != nil || res.FunctionName == nil || *res.FunctionName != "my-step" {
			t.Fatalf("result = %+v", res)
		}
	},
	"step error is reported": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		started := time.Now().UnixMilli()
		_ = db.RecordOperationStart(ctx, turbine.RecordOperationStartInput{WorkflowUUID: "wf-1", FunctionID: 1, FunctionName: "s", StartedAt: started})
		if err := db.RecordOperationResult(ctx, turbine.RecordOperationResultInput{
			WorkflowUUID: "wf-1", FunctionID: 1, FunctionName: "s", ErrorMsg: ptr("bad"), StartedAt: started, EndedAt: started + 1,
		}); err != nil {
			t.Fatal(err)
		}
		res, err := db.CheckOperationExecution(ctx, turbine.CheckOperationExecutionInput{WorkflowUUID: "wf-1", FunctionID: 1})
		if err != nil || res == nil || res.ErrorMsg == nil || *res.ErrorMsg != "bad" {
			t.Fatalf("check = %+v, %v", res, err)
		}
	},
	"unfinished and unknown steps execute": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		if err := db.RecordOperationStart(ctx, turbine.RecordOperationStartInput{WorkflowUUID: "wf-1", FunctionID: 1, FunctionName: "s", StartedAt: 1}); err != nil {
			t.Fatal(err)
		}
		for _, fn := range []int{1, 99} {
			res, err := db.CheckOperationExecution(ctx, turbine.CheckOperationExecutionInput{WorkflowUUID: "wf-1", FunctionID: fn})
			if err != nil || res != nil {
				t.Fatalf("step %d: check = %+v, %v, want nil, nil", fn, res, err)
			}
		}
	},
	"restart resets a completed step": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		recordStep(t, db, "wf-1", 1, "old", ptr(`"x"`))
		if err := db.RecordOperationStart(ctx, turbine.RecordOperationStartInput{WorkflowUUID: "wf-1", FunctionID: 1, FunctionName: "new", StartedAt: 123}); err != nil {
			t.Fatal(err)
		}
		if res, err := db.CheckOperationExecution(ctx, turbine.CheckOperationExecutionInput{WorkflowUUID: "wf-1", FunctionID: 1}); err != nil || res != nil {
			t.Fatalf("check = %+v, %v, want nil, nil", res, err)
		}
		steps, _ := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "wf-1"})
		if len(steps) != 1 || steps[0].FunctionName != "new" || steps[0].StartedAt == nil || *steps[0].StartedAt != 123 ||
			(steps[0].EndedAt != nil && *steps[0].EndedAt != 0) || (steps[0].Output != nil && *steps[0].Output != "") {
			t.Fatalf("steps = %+v", steps)
		}
	},
	"result without start is a no-op": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		if err := db.RecordOperationResult(ctx, turbine.RecordOperationResultInput{WorkflowUUID: "wf-1", FunctionID: 5, EndedAt: 9}); err != nil {
			t.Fatal(err)
		}
		if steps, _ := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "wf-1"}); len(steps) != 0 {
			t.Fatalf("steps = %+v", steps)
		}
	},
	"check on missing or cancelled workflow": func(t *testing.T, db turbine.SystemDatabase) {
		if _, err := db.CheckOperationExecution(ctx, turbine.CheckOperationExecutionInput{WorkflowUUID: "nope", FunctionID: 1}); !hasCode(err, turbine.ErrWorkflowNotFound) {
			t.Fatalf("err = %v, want ErrWorkflowNotFound", err)
		}
		insert(t, db, status("wf-1"))
		recordStep(t, db, "wf-1", 1, "s", ptr(`1`))
		if _, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CheckOperationExecution(ctx, turbine.CheckOperationExecutionInput{WorkflowUUID: "wf-1", FunctionID: 1}); !hasCode(err, turbine.ErrCancelled) {
			t.Fatalf("err = %v, want ErrCancelled", err)
		}
	},
	"get steps ordered": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		recordStep(t, db, "wf-1", 3, "c", ptr(`3`))
		recordStep(t, db, "wf-1", 1, "a", ptr(`1`))
		recordStep(t, db, "wf-1", 2, "b", ptr(`2`))
		steps, err := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "wf-1"})
		if err != nil || len(steps) != 3 {
			t.Fatalf("steps = %+v, %v", steps, err)
		}
		for i, s := range steps {
			if s.FunctionID != i+1 || s.WorkflowUUID != "wf-1" {
				t.Fatalf("steps = %+v", steps)
			}
		}
		if unknown, err := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "nope"}); err != nil || len(unknown) != 0 {
			t.Fatalf("unknown workflow: %v, %v", unknown, err)
		}
	},
	"child workflows": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("parent"))
		if got, err := db.CheckChildWorkflow(ctx, "parent", 1); err != nil || got != nil {
			t.Fatalf("check = %v, %v, want nil, nil", got, err)
		}
		if err := db.RecordChildWorkflow(ctx, turbine.RecordChildWorkflowInput{WorkflowUUID: "parent", FunctionID: 1, ChildWorkflowID: "child"}); err != nil {
			t.Fatal(err)
		}
		if got, err := db.CheckChildWorkflow(ctx, "parent", 1); err != nil || got == nil || *got != "child" {
			t.Fatalf("check = %v, %v", got, err)
		}
		if err := db.RecordChildWorkflow(ctx, turbine.RecordChildWorkflowInput{WorkflowUUID: "parent", FunctionID: 1, ChildWorkflowID: "child2"}); err == nil {
			t.Fatal("recording the same step twice must fail")
		}

		// The child waits for the result: checkpoint is idempotent.
		if err := db.RecordChildGetResult(ctx, turbine.RecordChildGetResultInput{WorkflowUUID: "parent", FunctionID: 2, Output: ptr(`"r1"`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordChildGetResult(ctx, turbine.RecordChildGetResultInput{WorkflowUUID: "parent", FunctionID: 2, Output: ptr(`"r2"`)}); err != nil {
			t.Fatalf("second RecordChildGetResult: %v", err)
		}
		steps, _ := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "parent"})
		if len(steps) != 2 {
			t.Fatalf("steps = %+v", steps)
		}
		if steps[0].FunctionName != "childWorkflow" || steps[0].ChildWorkflowID == nil || *steps[0].ChildWorkflowID != "child" {
			t.Fatalf("child step = %+v", steps[0])
		}
		if steps[1].FunctionName != "pt.getResult" || steps[1].Output == nil || *steps[1].Output != `"r1"` {
			t.Fatalf("getResult step = %+v", steps[1])
		}
	},
	"child workflow is linked by parent id": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("parent"))
		child := status("child")
		child.ParentWorkflowID = "parent"
		insert(t, db, child)
		if got := get(t, db, "child"); got.ParentWorkflowID != "parent" {
			t.Fatalf("parent = %q", got.ParentWorkflowID)
		}
	},
}

var messagingTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"send and recv in order": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		for _, m := range []string{`"a"`, `"b"`} {
			if err := db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(m)}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
		}
		for i, want := range []string{`"a"`, `"b"`} {
			got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: i + 1, Topic: "t"})
			if err != nil || got == nil || *got != want {
				t.Fatalf("recv = %v, %v, want %s", got, err, want)
			}
		}
		if got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 3, Topic: "t"}); err != nil || got != nil {
			t.Fatalf("recv on empty mailbox = %v, %v, want nil, nil", got, err)
		}
	},
	"topics and destinations are isolated": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		insert(t, db, status("wf-2"))
		_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(`1`)})
		for _, in := range []turbine.RecvInput{
			{WorkflowUUID: "wf-1", Topic: "other"},
			{WorkflowUUID: "wf-2", Topic: "t"},
		} {
			if got, err := db.Recv(ctx, in); err != nil || got != nil {
				t.Fatalf("recv %+v = %v, %v, want nil, nil", in, got, err)
			}
		}
	},
	"nil message is received as JSON null": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t"})
		got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t"})
		if err != nil || got == nil || *got != "null" {
			t.Fatalf("recv = %v, %v, want null", got, err)
		}
	},
	"recv timeout": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		start := time.Now()
		got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", Topic: "t", Timeout: 200 * time.Millisecond})
		if err != nil || got != nil {
			t.Fatalf("recv = %v, %v, want nil, nil", got, err)
		}
		if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
			t.Fatalf("returned after %v, want to wait for the timeout", elapsed)
		}
	},
	"recv blocks until a message arrives": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		var got *string
		var err error
		done := await(func() {
			got, err = db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", Topic: "t", Timeout: 10 * time.Second})
		})
		notDone(t, done, "Recv")
		if serr := db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(`"wake"`)}); serr != nil {
			t.Fatal(serr)
		}
		waitDone(t, done, "Recv")
		if err != nil || got == nil || *got != `"wake"` {
			t.Fatalf("recv = %v, %v", got, err)
		}
	},
	"recv honors context": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		c, cancel := context.WithCancel(ctx)
		var got *string
		var err error
		done := await(func() {
			got, err = db.Recv(c, turbine.RecvInput{WorkflowUUID: "wf-1", Topic: "t", Timeout: time.Minute})
		})
		notDone(t, done, "Recv")
		cancel()
		waitDone(t, done, "Recv")
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("recv = %v, %v, want nil, context.Canceled", got, err)
		}
	},
	"producer key makes send idempotent": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		in := turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(`"once"`), ProducerWorkflow: "producer", ProducerStepID: 4}
		for range 3 {
			if err := db.Send(ctx, in); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t"}); got == nil || *got != `"once"` {
			t.Fatalf("first recv = %v", got)
		}
		if got, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 2, Topic: "t"}); got != nil {
			t.Fatalf("second recv = %v, want nil: duplicate producer key must not deliver twice", *got)
		}
		in.ProducerStepID = 5
		_ = db.Send(ctx, in)
		if got, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 3, Topic: "t"}); got == nil {
			t.Fatal("a different producer step must deliver")
		}
	},
	"without producer every send delivers": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		for range 3 {
			_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(`1`)})
		}
		n := 0
		for {
			got, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: n + 1, Topic: "t"})
			if got == nil {
				break
			}
			n++
		}
		if n != 3 {
			t.Fatalf("received %d messages, want 3", n)
		}
	},
	"each message goes to exactly one receiver": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		const messages = 20
		for i := range messages {
			_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(fmt.Sprintf("%d", i))})
		}
		var mu sync.Mutex
		seen := map[string]int{}
		var wg sync.WaitGroup
		var step atomic.Int64
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					fn := int(step.Add(1))
					got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: fn, Topic: "t"})
					if err != nil || got == nil {
						return
					}
					mu.Lock()
					seen[*got]++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if len(seen) != messages {
			t.Fatalf("received %d distinct messages, want %d", len(seen), messages)
		}
		for m, n := range seen {
			if n != 1 {
				t.Fatalf("message %s delivered %d times", m, n)
			}
		}
	},
}

var eventTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"set and get": func(t *testing.T, db turbine.SystemDatabase) {
		if err := db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: "wf-1", Key: "k", Value: ptr(`"v"`)}); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-1", Key: "k"})
		if err != nil || got == nil || *got != `"v"` {
			t.Fatalf("get = %v, %v", got, err)
		}
	},
	"last write wins": func(t *testing.T, db turbine.SystemDatabase) {
		for _, v := range []string{`"1"`, `"2"`} {
			if err := db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: "wf-1", Key: "k", Value: ptr(v)}); err != nil {
				t.Fatal(err)
			}
		}
		got, _ := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-1", Key: "k"})
		if got == nil || *got != `"2"` {
			t.Fatalf("get = %v", got)
		}
	},
	"nil value is an empty event": func(t *testing.T, db turbine.SystemDatabase) {
		_ = db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: "wf-1", Key: "k"})
		got, err := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-1", Key: "k"})
		if err != nil || got == nil || *got != "" {
			t.Fatalf("get = %v, %v, want empty string", got, err)
		}
	},
	"missing event": func(t *testing.T, db turbine.SystemDatabase) {
		got, err := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "unknown-wf", Key: "k"})
		if err != nil || got != nil {
			t.Fatalf("get = %v, %v, want nil, nil", got, err)
		}
	},
	"timeout": func(t *testing.T, db turbine.SystemDatabase) {
		start := time.Now()
		got, err := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-1", Key: "k", Timeout: 200 * time.Millisecond})
		if err != nil || got != nil {
			t.Fatalf("get = %v, %v, want nil, nil", got, err)
		}
		if time.Since(start) < 150*time.Millisecond {
			t.Fatal("returned before the timeout")
		}
	},
	"blocking get wakes on set": func(t *testing.T, db turbine.SystemDatabase) {
		var got *string
		var err error
		done := await(func() {
			got, err = db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-1", Key: "k", Timeout: 10 * time.Second})
		})
		notDone(t, done, "GetEvent")
		if serr := db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: "wf-1", Key: "k", Value: ptr(`"now"`)}); serr != nil {
			t.Fatal(serr)
		}
		waitDone(t, done, "GetEvent")
		if err != nil || got == nil || *got != `"now"` {
			t.Fatalf("get = %v, %v", got, err)
		}
	},
	"blocking get honors context": func(t *testing.T, db turbine.SystemDatabase) {
		c, cancel := context.WithCancel(ctx)
		var got *string
		var err error
		done := await(func() {
			got, err = db.GetEvent(c, turbine.GetEventInput{TargetWorkflowUUID: "wf-1", Key: "k", Timeout: time.Minute})
		})
		notDone(t, done, "GetEvent")
		cancel()
		waitDone(t, done, "GetEvent")
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("get = %v, %v, want nil, context.Canceled", got, err)
		}
	},
	"keys are per workflow": func(t *testing.T, db turbine.SystemDatabase) {
		_ = db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: "wf-1", Key: "k", Value: ptr(`1`)})
		got, _ := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-2", Key: "k"})
		if got != nil {
			t.Fatalf("get = %v, want nil", *got)
		}
	},
}

var queueTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"dequeue claims enqueued rows in creation order": func(t *testing.T, db turbine.SystemDatabase) {
		base := time.Now().Add(-time.Minute)
		for i, id := range []string{"c", "a", "b"} {
			s := enqueued(id, "q")
			s.CreatedAt = base.Add(time.Duration(i) * time.Second)
			s.Input = `"in-` + id + `"`
			insert(t, db, s)
		}
		insert(t, db, enqueued("other-queue", "q2"))

		first := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q", ExecutorID: "exec-9", AppVersion: "v2", Limit: 2})
		if !slices.Equal(dequeuedIDs(first), []string{"c", "a"}) && !slices.Equal(dequeuedIDs(first), []string{"a", "c"}) {
			t.Fatalf("first batch = %v, want c and a", dequeuedIDs(first))
		}
		for _, d := range first {
			if d.QueueName != "q" || d.Name != "wf" || d.Input == nil || *d.Input != `"in-`+d.WorkflowID+`"` {
				t.Fatalf("dequeued = %+v", d)
			}
		}
		got := get(t, db, "c")
		if got.Status != turbine.StatusPending || got.ExecutorID != "exec-9" || got.ApplicationVersion != "v2" {
			t.Fatalf("claimed row = %+v", got)
		}
		second := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q"})
		if !slices.Equal(dequeuedIDs(second), []string{"b"}) {
			t.Fatalf("second batch = %v", dequeuedIDs(second))
		}
		if third := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q"}); len(third) != 0 {
			t.Fatalf("third batch = %v", dequeuedIDs(third))
		}
	},
	"worker concurrency": func(t *testing.T, db turbine.SystemDatabase) {
		for i := range 4 {
			insert(t, db, enqueued(fmt.Sprintf("wf-%d", i), "q"))
		}
		in := turbine.DequeueWorkflowsInput{QueueName: "q", WorkerConcurrency: ptr(2)}
		first := dequeue(t, db, in)
		if len(first) != 2 {
			t.Fatalf("first = %d, want 2", len(first))
		}
		if blocked := dequeue(t, db, in); len(blocked) != 0 {
			t.Fatalf("blocked = %d, want 0", len(blocked))
		}
		// Another executor has its own worker budget.
		in.ExecutorID = "exec-2"
		if other := dequeue(t, db, in); len(other) != 2 {
			t.Fatalf("other executor = %d, want 2", len(other))
		}
	},
	"worker concurrency frees on completion": func(t *testing.T, db turbine.SystemDatabase) {
		for i := range 3 {
			insert(t, db, enqueued(fmt.Sprintf("wf-%d", i), "q"))
		}
		in := turbine.DequeueWorkflowsInput{QueueName: "q", WorkerConcurrency: ptr(1)}
		first := dequeue(t, db, in)
		if len(first) != 1 || len(dequeue(t, db, in)) != 0 {
			t.Fatal("worker concurrency 1 must claim exactly one row")
		}
		complete(t, db, first[0].WorkflowID, turbine.StatusSuccess, nil, nil)
		if next := dequeue(t, db, in); len(next) != 1 {
			t.Fatalf("after completion = %d, want 1", len(next))
		}
	},
	"global concurrency": func(t *testing.T, db turbine.SystemDatabase) {
		for i := range 5 {
			insert(t, db, enqueued(fmt.Sprintf("wf-%d", i), "q"))
		}
		in := turbine.DequeueWorkflowsInput{QueueName: "q", GlobalConcurrency: ptr(3), ExecutorID: "exec-1"}
		if got := dequeue(t, db, in); len(got) != 3 {
			t.Fatalf("exec-1 = %d, want 3", len(got))
		}
		in.ExecutorID = "exec-2"
		if got := dequeue(t, db, in); len(got) != 0 {
			t.Fatalf("exec-2 = %d, want 0: the limit is shared by every executor", len(got))
		}
	},
	"rate limit": func(t *testing.T, db turbine.SystemDatabase) {
		for i := range 4 {
			insert(t, db, enqueued(fmt.Sprintf("wf-%d", i), "q"))
		}
		in := turbine.DequeueWorkflowsInput{QueueName: "q", RateLimit: &turbine.RateLimiter{Limit: 3, Period: time.Minute}}
		if got := dequeue(t, db, in); len(got) != 3 {
			t.Fatalf("first = %d, want 3", len(got))
		}
		if got := dequeue(t, db, in); len(got) != 0 {
			t.Fatalf("second = %d, want 0 within the period", len(got))
		}
	},
	"rate limit period expires": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, enqueued("wf-1", "q"))
		insert(t, db, enqueued("wf-2", "q"))
		in := turbine.DequeueWorkflowsInput{QueueName: "q", RateLimit: &turbine.RateLimiter{Limit: 1, Period: 300 * time.Millisecond}}
		if got := dequeue(t, db, in); len(got) != 1 {
			t.Fatalf("first = %d, want 1", len(got))
		}
		if got := dequeue(t, db, in); len(got) != 0 {
			t.Fatalf("second = %d, want 0", len(got))
		}
		time.Sleep(400 * time.Millisecond)
		if got := dequeue(t, db, in); len(got) != 1 {
			t.Fatalf("after the period = %d, want 1", len(got))
		}
	},
	"priority": func(t *testing.T, db turbine.SystemDatabase) {
		base := time.Now().Add(-time.Minute)
		for i, p := range []int{5, 1, 3} {
			s := enqueued(fmt.Sprintf("p%d", p), "q")
			s.Priority = p
			s.CreatedAt = base.Add(time.Duration(i) * time.Second)
			insert(t, db, s)
		}
		var order []string
		for range 3 {
			got := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q", PriorityEnabled: true, Limit: 1})
			order = append(order, dequeuedIDs(got)...)
		}
		if !slices.Equal(order, []string{"p1", "p3", "p5"}) {
			t.Fatalf("order = %v, want [p1 p3 p5]", order)
		}
	},
	"without priority creation order wins": func(t *testing.T, db turbine.SystemDatabase) {
		base := time.Now().Add(-time.Minute)
		for i, p := range []int{5, 1} {
			s := enqueued(fmt.Sprintf("p%d", p), "q")
			s.Priority = p
			s.CreatedAt = base.Add(time.Duration(i) * time.Second)
			insert(t, db, s)
		}
		got := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q", Limit: 1})
		if !slices.Equal(dequeuedIDs(got), []string{"p5"}) {
			t.Fatalf("dequeued = %v, want [p5]", dequeuedIDs(got))
		}
	},
	"partitions": func(t *testing.T, db turbine.SystemDatabase) {
		for _, p := range []string{"a", "a", "b"} {
			s := enqueued(fmt.Sprintf("%s-%d", p, time.Now().UnixNano()), "q")
			s.QueuePartitionKey = p
			insert(t, db, s)
			time.Sleep(2 * time.Millisecond)
		}
		parts, err := db.GetQueuePartitions(ctx, "q")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(parts)
		if !slices.Equal(parts, []string{"a", "b"}) {
			t.Fatalf("partitions = %v", parts)
		}
		in := turbine.DequeueWorkflowsInput{QueueName: "q", Partitioned: true, PartitionKey: "b", GlobalConcurrency: ptr(1)}
		got := dequeue(t, db, in)
		if len(got) != 1 {
			t.Fatalf("partition b = %d rows, want 1", len(got))
		}
		if w := get(t, db, got[0].WorkflowID); w.QueuePartitionKey != "b" {
			t.Fatalf("claimed partition %q, want b", w.QueuePartitionKey)
		}
		// Concurrency is counted per partition: partition "a" is not blocked by b.
		in.PartitionKey = "a"
		if got := dequeue(t, db, in); len(got) != 1 {
			t.Fatalf("partition a = %d rows, want 1", len(got))
		}
	},
	"partitions of terminal workflows": func(t *testing.T, db turbine.SystemDatabase) {
		if parts, err := db.GetQueuePartitions(ctx, "q"); err != nil || len(parts) != 0 {
			t.Fatalf("empty queue partitions = %v, %v", parts, err)
		}
		s := enqueued("wf-1", "q")
		s.QueuePartitionKey = "kept"
		insert(t, db, s)
		complete(t, db, "wf-1", turbine.StatusSuccess, nil, nil) // keeps queue_name
		s2 := enqueued("wf-2", "q")
		s2.QueuePartitionKey = "gone"
		insert(t, db, s2)
		if _, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-2"}); err != nil { // clears queue_name
			t.Fatal(err)
		}
		insert(t, db, enqueued("wf-3", "q")) // empty keys are not partitions
		parts, err := db.GetQueuePartitions(ctx, "q")
		if err != nil || !slices.Equal(parts, []string{"kept"}) {
			t.Fatalf("partitions = %v, %v, want [kept]", parts, err)
		}
	},
	"default batch limit": func(t *testing.T, db turbine.SystemDatabase) {
		for i := range turbine.DefaultDequeueLimit + 3 {
			insert(t, db, enqueued(fmt.Sprintf("wf-%03d", i), "q"))
		}
		if got := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q"}); len(got) != turbine.DefaultDequeueLimit {
			t.Fatalf("claimed %d, want DefaultDequeueLimit (%d)", len(got), turbine.DefaultDequeueLimit)
		}
	},
	"concurrent dequeue never double claims": func(t *testing.T, db turbine.SystemDatabase) {
		const rows = 30
		for i := range rows {
			insert(t, db, enqueued(fmt.Sprintf("wf-%03d", i), "q"))
		}
		var mu sync.Mutex
		claimed := map[string]int{}
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					got, err := db.DequeueWorkflows(ctx, turbine.DequeueWorkflowsInput{QueueName: "q", ExecutorID: fmt.Sprintf("e%d", w), Limit: 3})
					if err != nil {
						t.Errorf("DequeueWorkflows: %v", err)
						return
					}
					if len(got) == 0 {
						return
					}
					mu.Lock()
					for _, d := range got {
						claimed[d.WorkflowID]++
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if len(claimed) != rows {
			t.Fatalf("claimed %d distinct rows, want %d", len(claimed), rows)
		}
		for id, n := range claimed {
			if n != 1 {
				t.Fatalf("%s claimed %d times", id, n)
			}
		}
	},
	"clear queue assignment": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, enqueued("wf-1", "q"))
		if got := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q"}); len(got) != 1 {
			t.Fatal("expected to claim the row")
		}
		owner := get(t, db, "wf-1").ExecutorID
		if owner == "" {
			t.Fatal("dequeue must record the claiming executor")
		}
		// Another executor than the owner: nothing to do, row untouched.
		if changed, err := db.ClearQueueAssignment(ctx, "wf-1", owner+"-other"); err != nil || changed {
			t.Fatalf("clear by other executor = %v, %v, want false, nil", changed, err)
		}
		if got := get(t, db, "wf-1"); got.Status != turbine.StatusPending || got.QueueName != "q" {
			t.Fatalf("stored after foreign clear = %+v", got)
		}
		ch := db.WaitForEnqueue(ctx, "q")
		changed, err := db.ClearQueueAssignment(ctx, "wf-1", owner)
		if err != nil || !changed {
			t.Fatalf("clear = %v, %v", changed, err)
		}
		got := get(t, db, "wf-1")
		if got.Status != turbine.StatusEnqueued || got.QueueName != "q" {
			t.Fatalf("stored = %+v, want ENQUEUED on the original queue", got)
		}
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("original queue waiter not notified")
		}
		// No longer PENDING: nothing to do.
		if changed, err := db.ClearQueueAssignment(ctx, "wf-1", owner); err != nil || changed {
			t.Fatalf("second clear = %v, %v, want false, nil", changed, err)
		}
		// Stale caller: another executor re-dequeued the workflow in between.
		again := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q", ExecutorID: "exec-new"})
		if len(again) != 1 {
			t.Fatalf("re-dequeue claimed %d rows, want 1", len(again))
		}
		if changed, err := db.ClearQueueAssignment(ctx, "wf-1", owner); err != nil || changed {
			t.Fatalf("stale clear = %v, %v, want false, nil", changed, err)
		}
		if got := get(t, db, "wf-1"); got.Status != turbine.StatusPending || got.ExecutorID != "exec-new" {
			t.Fatalf("stored after stale clear = %+v", got)
		}
		if _, err := db.ClearQueueAssignment(ctx, "nope", owner); err == nil {
			t.Fatal("missing workflow must return an error")
		}
	},
	"wait for enqueue is single shot and stoppable": func(t *testing.T, db turbine.SystemDatabase) {
		ch := db.WaitForEnqueue(ctx, "q")
		select {
		case <-ch:
			t.Fatal("fired without a notification")
		case <-time.After(50 * time.Millisecond):
		}
		stopped := db.WaitForEnqueue(ctx, "q")
		db.StopWaitForEnqueue("q", stopped)
		db.StopWaitForEnqueue("q", stopped)
		db.StopWaitForEnqueue("q", make(chan struct{}))

		insert(t, db, enqueued("wf-1", "q"))
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("waiter not notified")
		}
		db.StopWaitForEnqueue("q", ch) // after it fired
		select {
		case <-stopped:
			t.Fatal("a stopped waiter must not fire")
		case <-time.After(50 * time.Millisecond):
		}
	},
	"enqueue on another queue does not notify": func(t *testing.T, db turbine.SystemDatabase) {
		ch := db.WaitForEnqueue(ctx, "q1")
		insert(t, db, enqueued("wf-1", "q2"))
		select {
		case <-ch:
			t.Fatal("notified for a different queue")
		case <-time.After(100 * time.Millisecond):
		}
	},
}

var appStatusTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"update app status": func(t *testing.T, db turbine.SystemDatabase) {
		s := status("wf-1")
		s.UpdatedAt = time.Now().Add(-time.Hour)
		insert(t, db, s)
		if err := db.UpdateAppStatus(ctx, turbine.UpdateAppStatusInput{WorkflowID: "wf-1", AppStatus: "waiting", AppStatusColor: "yellow"}); err != nil {
			t.Fatal(err)
		}
		got := get(t, db, "wf-1")
		if got.AppStatus != "waiting" || got.AppStatusColor != "yellow" || time.Since(got.UpdatedAt) > time.Minute {
			t.Fatalf("stored = %+v", got)
		}
		res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: status("wf-1")})
		if err != nil || res.AppStatus != "waiting" || res.AppStatusColor != "yellow" {
			t.Fatalf("InsertStatus result = %+v, %v", res, err)
		}
	},
	"missing workflow": func(t *testing.T, db turbine.SystemDatabase) {
		if err := db.UpdateAppStatus(ctx, turbine.UpdateAppStatusInput{WorkflowID: "nope", AppStatus: "x", AppStatusColor: "red"}); err == nil {
			t.Fatal("expected an error")
		}
	},
}

var deleteTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"missing workflow": func(t *testing.T, db turbine.SystemDatabase) {
		ok, err := db.DeleteWorkflow(ctx, turbine.DeleteWorkflowInput{WorkflowID: "nope"})
		if ok || err != nil {
			t.Fatalf("delete = %v, %v, want false, nil", ok, err)
		}
	},
	"active workflows are refused": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("pending"))
		insert(t, db, enqueued("queued", "q"))
		for _, id := range []string{"pending", "queued"} {
			ok, err := db.DeleteWorkflow(ctx, turbine.DeleteWorkflowInput{WorkflowID: id})
			if ok || !hasCode(err, turbine.ErrWorkflowActive) {
				t.Fatalf("delete %s = %v, %v, want false, ErrWorkflowActive", id, ok, err)
			}
			if !exists(t, db, id) {
				t.Fatalf("active workflow %s was deleted", id)
			}
		}
	},
	"terminal workflow is deleted with its dependents": func(t *testing.T, db turbine.SystemDatabase) {
		for _, id := range []string{"wf-1", "wf-2"} {
			insert(t, db, status(id))
			recordStep(t, db, id, 1, "s", ptr(`1`))
			if err := db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: id, Key: "k", Value: ptr(`"v"`)}); err != nil {
				t.Fatal(err)
			}
			if err := db.Send(ctx, turbine.SendInput{DestinationUUID: id, Topic: "t", Message: ptr(`1`)}); err != nil {
				t.Fatal(err)
			}
			complete(t, db, id, turbine.StatusSuccess, nil, nil)
		}
		ok, err := db.DeleteWorkflow(ctx, turbine.DeleteWorkflowInput{WorkflowID: "wf-1"})
		if !ok || err != nil {
			t.Fatalf("delete = %v, %v, want true, nil", ok, err)
		}
		if exists(t, db, "wf-1") {
			t.Fatal("workflow still exists")
		}
		if steps, _ := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "wf-1"}); len(steps) != 0 {
			t.Fatalf("steps left: %d", len(steps))
		}
		if ev, _ := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-1", Key: "k"}); ev != nil {
			t.Fatal("event left")
		}
		if msg, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", Topic: "t"}); msg != nil {
			t.Fatal("notification left")
		}

		// The other workflow and its dependents are untouched.
		if !exists(t, db, "wf-2") {
			t.Fatal("other workflow was deleted")
		}
		if steps, _ := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "wf-2"}); len(steps) != 1 {
			t.Fatalf("other workflow steps = %d, want 1", len(steps))
		}
		if ev, _ := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: "wf-2", Key: "k"}); ev == nil {
			t.Fatal("other workflow event was deleted")
		}
		if msg, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-2", Topic: "t"}); msg == nil {
			t.Fatal("other workflow notification was deleted")
		}

		// Deleting twice reports missing.
		if ok, err := db.DeleteWorkflow(ctx, turbine.DeleteWorkflowInput{WorkflowID: "wf-1"}); ok || err != nil {
			t.Fatalf("second delete = %v, %v, want false, nil", ok, err)
		}
	},
	"cancelled workflow can be deleted": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		if _, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "wf-1"}); err != nil {
			t.Fatal(err)
		}
		if ok, err := db.DeleteWorkflow(ctx, turbine.DeleteWorkflowInput{WorkflowID: "wf-1"}); !ok || err != nil {
			t.Fatalf("delete = %v, %v, want true, nil", ok, err)
		}
	},
}

var gcTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"deletes old terminal workflows with their data": func(t *testing.T, db turbine.SystemDatabase) {
		old := time.Now().Add(-2 * time.Hour)
		for id, st := range map[string]turbine.StatusType{
			"ok": turbine.StatusSuccess, "err": turbine.StatusError, "cancelled": turbine.StatusCancelled,
		} {
			s := status(id)
			s.CreatedAt = old
			insert(t, db, s)
			recordStep(t, db, id, 1, "s", ptr(`1`))
			_ = db.SetEvent(ctx, turbine.SetEventInput{WorkflowUUID: id, Key: "k", Value: ptr(`1`)})
			_ = db.Send(ctx, turbine.SendInput{DestinationUUID: id, Topic: "t", Message: ptr(`1`)})
			if st == turbine.StatusCancelled {
				_, _ = db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: id})
			} else {
				complete(t, db, id, st, nil, nil)
			}
		}
		dead := status("dead")
		dead.CreatedAt = old
		in := turbine.InsertStatusInput{Status: dead, MaxRetries: 1, IncrementAttempts: true}
		insert(t, db, dead)
		_, _ = db.InsertStatus(ctx, in)
		_, _ = db.InsertStatus(ctx, in)

		if err := db.GarbageCollectWorkflows(ctx, turbine.GarbageCollectInput{CutoffTime: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"ok", "err", "cancelled", "dead"} {
			if exists(t, db, id) {
				t.Fatalf("workflow %s survived GC", id)
			}
			if steps, _ := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: id}); len(steps) != 0 {
				t.Fatalf("steps of %s survived GC", id)
			}
			if ev, _ := db.GetEvent(ctx, turbine.GetEventInput{TargetWorkflowUUID: id, Key: "k"}); ev != nil {
				t.Fatalf("event of %s survived GC", id)
			}
			if msg, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: id, Topic: "t"}); msg != nil {
				t.Fatalf("message of %s survived GC", id)
			}
		}
	},
	"keeps recent, pending and enqueued workflows": func(t *testing.T, db turbine.SystemDatabase) {
		old := time.Now().Add(-2 * time.Hour)
		pending := status("pending")
		pending.CreatedAt = old
		insert(t, db, pending)
		queued := enqueued("queued", "q")
		queued.CreatedAt = old
		insert(t, db, queued)
		insert(t, db, status("recent"))
		complete(t, db, "recent", turbine.StatusSuccess, nil, nil)
		recordStep(t, db, "pending", 1, "s", ptr(`1`))

		if err := db.GarbageCollectWorkflows(ctx, turbine.GarbageCollectInput{CutoffTime: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"pending", "queued", "recent"} {
			if !exists(t, db, id) {
				t.Fatalf("workflow %s was collected", id)
			}
		}
		if steps, _ := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: "pending"}); len(steps) != 1 {
			t.Fatal("steps of a kept workflow must stay")
		}
	},
	"cutoff is strict": func(t *testing.T, db turbine.SystemDatabase) {
		at := time.Now().Add(-time.Hour).Round(time.Millisecond)
		s := status("wf-1")
		s.CreatedAt = at
		insert(t, db, s)
		complete(t, db, "wf-1", turbine.StatusSuccess, nil, nil)
		if err := db.GarbageCollectWorkflows(ctx, turbine.GarbageCollectInput{CutoffTime: at}); err != nil {
			t.Fatal(err)
		}
		if !exists(t, db, "wf-1") {
			t.Fatal("created_at == cutoff must not be collected")
		}
		if err := db.GarbageCollectWorkflows(ctx, turbine.GarbageCollectInput{CutoffTime: at.Add(time.Millisecond)}); err != nil {
			t.Fatal(err)
		}
		if exists(t, db, "wf-1") {
			t.Fatal("created_at < cutoff must be collected")
		}
	},
	"nothing to collect": func(t *testing.T, db turbine.SystemDatabase) {
		if err := db.GarbageCollectWorkflows(ctx, turbine.GarbageCollectInput{CutoffTime: time.Now()}); err != nil {
			t.Fatal(err)
		}
	},
}

func listKV(t *testing.T, db turbine.SystemDatabase, in turbine.ListKVInput) turbine.KVPage {
	t.Helper()
	page, err := db.ListKV(ctx, in)
	if err != nil {
		t.Fatalf("ListKV: %v", err)
	}
	return page
}

func kvKeys(items []turbine.KVEntry) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Key
	}
	return out
}

var kvTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"set get delete": func(t *testing.T, db turbine.SystemDatabase) {
		if err := db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`{"a":1}`)}); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetKV(ctx, turbine.GetKVInput{Key: "k"})
		if err != nil || got == nil || *got != `{"a":1}` {
			t.Fatalf("get = %v, %v", got, err)
		}
		if err := db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`2`)}); err != nil {
			t.Fatal(err)
		}
		if got, _ := db.GetKV(ctx, turbine.GetKVInput{Key: "k"}); got == nil || *got != `2` {
			t.Fatalf("overwrite = %v", got)
		}
		if err := db.DeleteKV(ctx, turbine.DeleteKVInput{Key: "k"}); err != nil {
			t.Fatal(err)
		}
		if got, err := db.GetKV(ctx, turbine.GetKVInput{Key: "k"}); err != nil || got != nil {
			t.Fatalf("after delete = %v, %v, want nil, nil", got, err)
		}
	},
	"missing key": func(t *testing.T, db turbine.SystemDatabase) {
		if got, err := db.GetKV(ctx, turbine.GetKVInput{Key: "nope"}); err != nil || got != nil {
			t.Fatalf("get = %v, %v, want nil, nil", got, err)
		}
		if err := db.DeleteKV(ctx, turbine.DeleteKVInput{Key: "nope"}); err != nil {
			t.Fatalf("deleting a missing key: %v", err)
		}
	},
	"nil value is empty string": func(t *testing.T, db turbine.SystemDatabase) {
		if err := db.SetKV(ctx, turbine.SetKVInput{Key: "k"}); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetKV(ctx, turbine.GetKVInput{Key: "k"})
		if err != nil || got == nil || *got != "" {
			t.Fatalf("get = %v, %v, want empty string", got, err)
		}
	},
	"concurrent writers last write wins": func(t *testing.T, db turbine.SystemDatabase) {
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(fmt.Sprintf("%d", i))}); err != nil {
					t.Errorf("SetKV: %v", err)
				}
			}()
		}
		wg.Wait()
		if page := listKV(t, db, turbine.ListKVInput{}); page.Total != 1 {
			t.Fatalf("total = %d, want a single row for the key", page.Total)
		}
	},
	"schema semantics": func(t *testing.T, db turbine.SystemDatabase) {
		schema := `{"type":"object"}`
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`{}`), Schema: &schema})
		entry := listKV(t, db, turbine.ListKVInput{Key: "k"}).Items[0]
		if entry.Schema == nil || *entry.Schema != schema {
			t.Fatalf("schema = %v, want %s", entry.Schema, schema)
		}
		// nil leaves the schema unchanged.
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`{"x":1}`)})
		entry = listKV(t, db, turbine.ListKVInput{Key: "k"}).Items[0]
		if entry.Schema == nil || *entry.Schema != schema || entry.Value == nil || *entry.Value != `{"x":1}` {
			t.Fatalf("entry = %+v, want schema kept and value updated", entry)
		}
		// Replace.
		newSchema := `{"type":"string"}`
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`"s"`), Schema: &newSchema})
		if entry = listKV(t, db, turbine.ListKVInput{Key: "k"}).Items[0]; entry.Schema == nil || *entry.Schema != newSchema {
			t.Fatalf("schema = %v, want %s", entry.Schema, newSchema)
		}
		// Empty string removes it.
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`"s"`), Schema: ptr("")})
		if entry = listKV(t, db, turbine.ListKVInput{Key: "k"}).Items[0]; entry.Schema != nil {
			t.Fatalf("schema = %v, want nil after removal", *entry.Schema)
		}
	},
	"list ordering paging and total": func(t *testing.T, db turbine.SystemDatabase) {
		for _, k := range []string{"c", "a", "e", "b", "d"} {
			_ = db.SetKV(ctx, turbine.SetKVInput{Key: k, Value: ptr(`"` + k + `"`)})
		}
		page := listKV(t, db, turbine.ListKVInput{})
		if page.Total != 5 || !slices.Equal(kvKeys(page.Items), []string{"a", "b", "c", "d", "e"}) {
			t.Fatalf("page = %v (total %d)", kvKeys(page.Items), page.Total)
		}
		page = listKV(t, db, turbine.ListKVInput{Offset: 1, Limit: 2})
		if page.Total != 5 || !slices.Equal(kvKeys(page.Items), []string{"b", "c"}) {
			t.Fatalf("page = %v (total %d)", kvKeys(page.Items), page.Total)
		}
		page = listKV(t, db, turbine.ListKVInput{Offset: 99})
		if page.Total != 5 || len(page.Items) != 0 {
			t.Fatalf("past the end = %v (total %d)", kvKeys(page.Items), page.Total)
		}
		if page := listKV(t, db, turbine.ListKVInput{Limit: 100000}); len(page.Items) != 5 {
			t.Fatalf("huge limit = %d items", len(page.Items))
		}
	},
	"list default and maximum limit": func(t *testing.T, db turbine.SystemDatabase) {
		for i := range turbine.MaxQueryLimit + 5 {
			_ = db.SetKV(ctx, turbine.SetKVInput{Key: fmt.Sprintf("k%04d", i), Value: ptr(`1`)})
		}
		page := listKV(t, db, turbine.ListKVInput{})
		if len(page.Items) != turbine.DefaultQueryLimit || page.Total != turbine.MaxQueryLimit+5 {
			t.Fatalf("default: %d items, total %d", len(page.Items), page.Total)
		}
		page = listKV(t, db, turbine.ListKVInput{Limit: turbine.MaxQueryLimit * 2})
		if len(page.Items) != turbine.MaxQueryLimit {
			t.Fatalf("capped: %d items", len(page.Items))
		}
	},
	"list filters": func(t *testing.T, db turbine.SystemDatabase) {
		for _, k := range []string{"app.a", "app.b", "app_c", "100%", "other"} {
			_ = db.SetKV(ctx, turbine.SetKVInput{Key: k, Value: ptr(`1`)})
		}
		if page := listKV(t, db, turbine.ListKVInput{Prefix: "app."}); !slices.Equal(kvKeys(page.Items), []string{"app.a", "app.b"}) || page.Total != 2 {
			t.Fatalf("prefix app. = %v (total %d)", kvKeys(page.Items), page.Total)
		}
		if page := listKV(t, db, turbine.ListKVInput{Prefix: "100%"}); !slices.Equal(kvKeys(page.Items), []string{"100%"}) {
			t.Fatalf("prefix with wildcard = %v", kvKeys(page.Items))
		}
		if page := listKV(t, db, turbine.ListKVInput{Prefix: "app_"}); !slices.Equal(kvKeys(page.Items), []string{"app_c"}) {
			t.Fatalf("prefix with underscore = %v", kvKeys(page.Items))
		}
		if page := listKV(t, db, turbine.ListKVInput{Key: "other"}); !slices.Equal(kvKeys(page.Items), []string{"other"}) {
			t.Fatalf("exact key = %v", kvKeys(page.Items))
		}
		if page := listKV(t, db, turbine.ListKVInput{Key: "oth"}); len(page.Items) != 0 {
			t.Fatalf("partial exact key = %v", kvKeys(page.Items))
		}
	},
	"entry id is stable": func(t *testing.T, db turbine.SystemDatabase) {
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`1`)})
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "other", Value: ptr(`1`)})
		first := listKV(t, db, turbine.ListKVInput{Key: "k"}).Items[0]
		if first.ID == "" || first.ID == listKV(t, db, turbine.ListKVInput{Key: "other"}).Items[0].ID {
			t.Fatalf("ids must be non-empty and unique, got %q", first.ID)
		}
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`2`)})
		byID := listKV(t, db, turbine.ListKVInput{ID: first.ID})
		if byID.Total != 1 || byID.Items[0].Key != "k" || *byID.Items[0].Value != `2` {
			t.Fatalf("by id = %+v", byID)
		}
		if page := listKV(t, db, turbine.ListKVInput{ID: "no-such-id"}); page.Total != 0 || len(page.Items) != 0 {
			t.Fatalf("unknown id = %+v", page)
		}
	},
	"updated at": func(t *testing.T, db turbine.SystemDatabase) {
		before := time.Now().UnixMilli()
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`1`)})
		entry := listKV(t, db, turbine.ListKVInput{Key: "k"}).Items[0]
		if entry.UpdatedAt < before || entry.UpdatedAt > time.Now().UnixMilli() {
			t.Fatalf("updated_at = %d, want about now (%d)", entry.UpdatedAt, before)
		}
		time.Sleep(5 * time.Millisecond)
		_ = db.SetKV(ctx, turbine.SetKVInput{Key: "k", Value: ptr(`2`)})
		if again := listKV(t, db, turbine.ListKVInput{Key: "k"}).Items[0]; again.UpdatedAt <= entry.UpdatedAt {
			t.Fatalf("updated_at did not advance: %d -> %d", entry.UpdatedAt, again.UpdatedAt)
		}
	},
	"empty store": func(t *testing.T, db turbine.SystemDatabase) {
		if page := listKV(t, db, turbine.ListKVInput{}); page.Total != 0 || len(page.Items) != 0 {
			t.Fatalf("page = %+v", page)
		}
	},
}

// seedQuery inserts a fixed set of workflows used by the query and count tests.
//
//	id  name      status   queue  tags      parent  created(ms)  updated(ms)
//	w1  Alpha     SUCCESS  q1     [x]       -       base+0       base+500
//	w2  alpine    ERROR    q1     [x,y]     w1      base+1000    base+1500
//	w3  Beta      ENQUEUED q2     []        w1      base+2000    base+2100
//	w4  Gamma_1   CANCELLED q1    [y]       -       base+3000    base+3100
//	w5  Delta%    PENDING  -      [xy]      -       base+4000    base+4050
func seedQuery(t *testing.T, db turbine.SystemDatabase) (base int64) {
	t.Helper()
	base = time.Now().Add(-24 * time.Hour).Truncate(time.Hour).UnixMilli()
	rows := []struct {
		id, name string
		status   turbine.StatusType
		queue    string
		tags     []string
		parent   string
		created  int64
		updated  int64
	}{
		{"w1", "Alpha", turbine.StatusPending, "q1", []string{"x"}, "", 0, 500},
		{"w2", "alpine", turbine.StatusPending, "q1", []string{"x", "y"}, "w1", 1000, 1500},
		{"w3", "Beta", turbine.StatusEnqueued, "q2", nil, "w1", 2000, 2100},
		{"w4", "Gamma_1", turbine.StatusPending, "q1", []string{"y"}, "", 3000, 3100},
		{"w5", "Delta%", turbine.StatusPending, "", []string{"xy"}, "", 4000, 4050},
	}
	for _, r := range rows {
		s := turbine.Status{
			ID: r.id, Name: r.name, Status: r.status, QueueName: r.queue, Tags: r.tags,
			ParentWorkflowID: r.parent, ExecutorID: "exec-1",
			CreatedAt: time.UnixMilli(base + r.created), UpdatedAt: time.UnixMilli(base + r.updated),
			Input: `{"in":"` + r.id + `"}`,
		}
		insert(t, db, s)
	}
	complete(t, db, "w1", turbine.StatusSuccess, ptr(`"out1"`), nil)
	complete(t, db, "w2", turbine.StatusError, nil, ptr("failed 2"))
	if _, err := db.CancelWorkflow(ctx, turbine.CancelWorkflowInput{WorkflowID: "w4"}); err != nil {
		t.Fatal(err)
	}
	return base
}

func query(t *testing.T, db turbine.SystemDatabase, q turbine.WorkflowQuery) turbine.WorkflowPage {
	t.Helper()
	page, err := db.QueryWorkflows(ctx, q)
	if err != nil {
		t.Fatalf("QueryWorkflows(%+v): %v", q, err)
	}
	return page
}

var queryTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"no filter returns everything in creation order": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		page := query(t, db, turbine.WorkflowQuery{})
		wantIDs(t, page.Items, "w1", "w2", "w3", "w4", "w5")
		if page.Total != 5 {
			t.Fatalf("total = %d", page.Total)
		}
		if page := query(t, db, turbine.WorkflowQuery{}); page.Items[0].CreatedAt.IsZero() {
			t.Fatal("created_at not populated")
		}
	},
	"empty database": func(t *testing.T, db turbine.SystemDatabase) {
		if page := query(t, db, turbine.WorkflowQuery{}); len(page.Items) != 0 || page.Total != 0 {
			t.Fatalf("page = %+v", page)
		}
	},
	"filter by ids statuses names": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		wantIDs(t, query(t, db, turbine.WorkflowQuery{IDs: []string{"w3", "w1", "zzz"}}).Items, "w1", "w3")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{Statuses: []turbine.StatusType{turbine.StatusError, turbine.StatusCancelled}}).Items, "w2", "w4")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{Names: []string{"Alpha", "Beta"}}).Items, "w1", "w3")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{Names: []string{"alpha"}}).Items) // exact, case-sensitive
	},
	"name contains is a case insensitive literal substring": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		wantIDs(t, query(t, db, turbine.WorkflowQuery{NameContains: "alp"}).Items, "w1", "w2")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{NameContains: "ALPH"}).Items, "w1")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{NameContains: "_1"}).Items, "w4")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{NameContains: "%"}).Items, "w5")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{NameContains: "_"}).Items, "w4") // not a wildcard
	},
	"tags match any whole element": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		wantIDs(t, query(t, db, turbine.WorkflowQuery{Tags: []string{"x"}}).Items, "w1", "w2")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{Tags: []string{"y"}}).Items, "w2", "w4")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{Tags: []string{"y", "xy"}}).Items, "w2", "w4", "w5")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{Tags: []string{"nope"}}).Items)
	},
	"queue and parent": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		// w4 was cancelled, which clears its queue.
		wantIDs(t, query(t, db, turbine.WorkflowQuery{QueueName: "q1"}).Items, "w1", "w2")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{QueueName: "q2"}).Items, "w3")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{ParentWorkflowID: "w1"}).Items, "w2", "w3")
	},
	"created range is from inclusive to exclusive": func(t *testing.T, db turbine.SystemDatabase) {
		base := seedQuery(t, db)
		wantIDs(t, query(t, db, turbine.WorkflowQuery{CreatedFrom: base + 1000}).Items, "w2", "w3", "w4", "w5")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{CreatedTo: base + 3000}).Items, "w1", "w2", "w3")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{CreatedFrom: base + 1000, CreatedTo: base + 3000}).Items, "w2", "w3")
	},
	"filters are anded": func(t *testing.T, db turbine.SystemDatabase) {
		base := seedQuery(t, db)
		page := query(t, db, turbine.WorkflowQuery{Tags: []string{"x"}, Statuses: []turbine.StatusType{turbine.StatusError}, CreatedFrom: base})
		wantIDs(t, page.Items, "w2")
		if page.Total != 1 {
			t.Fatalf("total = %d", page.Total)
		}
	},
	"sorting": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		wantIDs(t, query(t, db, turbine.WorkflowQuery{SortDesc: true}).Items, "w5", "w4", "w3", "w2", "w1")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{SortField: turbine.WorkflowSortCreatedAt, SortDesc: true}).Items, "w5", "w4", "w3", "w2", "w1")
		// Names are compared within one case so the result does not depend on
		// the collation of the database.
		sub := []string{"w1", "w3", "w4", "w5"} // Alpha, Beta, Gamma_1, Delta%
		wantIDs(t, query(t, db, turbine.WorkflowQuery{IDs: sub, SortField: turbine.WorkflowSortName}).Items, "w1", "w3", "w5", "w4")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{IDs: sub, SortField: turbine.WorkflowSortName, SortDesc: true}).Items, "w4", "w5", "w3", "w1")
		byStatus := query(t, db, turbine.WorkflowQuery{SortField: turbine.WorkflowSortStatus}).Items
		var statuses []string
		for _, it := range byStatus {
			statuses = append(statuses, string(it.Status))
		}
		if !slices.IsSorted(statuses) {
			t.Fatalf("statuses not ascending: %v", statuses)
		}
	},
	"updated at sort": func(t *testing.T, db turbine.SystemDatabase) {
		for i, id := range []string{"a", "b", "c"} {
			s := status(id)
			s.UpdatedAt = time.UnixMilli(1_700_000_000_000 + int64(2-i)*1000) // c oldest... a newest
			insert(t, db, s)
		}
		wantIDs(t, query(t, db, turbine.WorkflowQuery{SortField: turbine.WorkflowSortUpdatedAt}).Items, "c", "b", "a")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{SortField: turbine.WorkflowSortUpdatedAt, SortDesc: true}).Items, "a", "b", "c")
	},
	"ties are broken by id": func(t *testing.T, db turbine.SystemDatabase) {
		at := time.Now().Add(-time.Hour)
		for _, id := range []string{"c", "a", "b"} {
			s := status(id)
			s.CreatedAt = at
			insert(t, db, s)
		}
		wantIDs(t, query(t, db, turbine.WorkflowQuery{}).Items, "a", "b", "c")
		wantIDs(t, query(t, db, turbine.WorkflowQuery{SortDesc: true}).Items, "a", "b", "c")
	},
	"pagination and total": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		page := query(t, db, turbine.WorkflowQuery{Offset: 1, Limit: 2})
		wantIDs(t, page.Items, "w2", "w3")
		if page.Total != 5 {
			t.Fatalf("total = %d, want 5 regardless of the page", page.Total)
		}
		page = query(t, db, turbine.WorkflowQuery{Offset: 4, Limit: 2})
		wantIDs(t, page.Items, "w5")
		page = query(t, db, turbine.WorkflowQuery{Offset: 50, Limit: 2})
		if len(page.Items) != 0 || page.Total != 5 {
			t.Fatalf("past the end = %+v", page)
		}
		page = query(t, db, turbine.WorkflowQuery{Tags: []string{"x"}, Limit: 1})
		if len(page.Items) != 1 || page.Total != 2 {
			t.Fatalf("filtered page = %d items, total %d, want 1, 2", len(page.Items), page.Total)
		}
		if page := query(t, db, turbine.WorkflowQuery{Offset: -3}); len(page.Items) != 5 {
			t.Fatalf("negative offset = %d items", len(page.Items))
		}
	},
	"default and maximum limit": func(t *testing.T, db turbine.SystemDatabase) {
		total := turbine.MaxQueryLimit + 5
		for i := range total {
			s := status(fmt.Sprintf("wf-%04d", i))
			s.CreatedAt = time.UnixMilli(1_700_000_000_000 + int64(i))
			insert(t, db, s)
		}
		page := query(t, db, turbine.WorkflowQuery{})
		if len(page.Items) != turbine.DefaultQueryLimit || page.Total != total {
			t.Fatalf("default: %d items, total %d", len(page.Items), page.Total)
		}
		page = query(t, db, turbine.WorkflowQuery{Limit: total * 2})
		if len(page.Items) != turbine.MaxQueryLimit || page.Total != total {
			t.Fatalf("capped: %d items, total %d", len(page.Items), page.Total)
		}
	},
	"returned fields": func(t *testing.T, db turbine.SystemDatabase) {
		base := seedQuery(t, db)
		w2 := get(t, db, "w2")
		if w2.Status != turbine.StatusError || w2.Name != "alpine" || w2.ParentWorkflowID != "w1" || w2.QueueName != "q1" ||
			w2.ExecutorID != "exec-1" || !w2.CreatedAt.Equal(time.UnixMilli(base+1000)) ||
			!slices.Equal(w2.Tags, []string{"x", "y"}) {
			t.Fatalf("w2 = %+v", w2)
		}
		if w2.Error == nil || w2.Error.Error() != "failed 2" {
			t.Fatalf("w2 error = %v", w2.Error)
		}
		if w2.Output != nil {
			t.Fatalf("w2 output = %#v, want nil", w2.Output)
		}
		if w1 := get(t, db, "w1"); w1.Error != nil || w1.Output == nil {
			t.Fatalf("w1 = %+v", w1)
		} else if out, ok := w1.Output.(*string); !ok || *out != `"out1"` {
			t.Fatalf("w1 output = %#v", w1.Output)
		}
	},
	"timeout deadline and fork reference": func(t *testing.T, db turbine.SystemDatabase) {
		s := status("wf-1")
		s.Timeout = 2 * time.Second
		s.Deadline = time.UnixMilli(time.Now().Add(time.Hour).UnixMilli())
		insert(t, db, s)
		got := get(t, db, "wf-1")
		if got.Timeout != 2*time.Second || !got.Deadline.Equal(s.Deadline) {
			t.Fatalf("timeout/deadline = %v / %v", got.Timeout, got.Deadline)
		}
		forkID, err := db.ForkWorkflow(ctx, turbine.ForkWorkflowInput{OriginalWorkflowID: "wf-1"})
		if err != nil {
			t.Fatal(err)
		}
		if f := get(t, db, forkID); f.ForkedFrom != "wf-1" {
			t.Fatalf("forked from = %q", f.ForkedFrom)
		}
	},
	"input and output are opt in": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		item := query(t, db, turbine.WorkflowQuery{IDs: []string{"w1"}}).Items[0]
		if item.Input != nil || item.Output != nil {
			t.Fatalf("input/output = %#v / %#v, want nil without opt in", item.Input, item.Output)
		}
		item = query(t, db, turbine.WorkflowQuery{IDs: []string{"w1"}, IncludeInput: true}).Items[0]
		if in, ok := item.Input.(*string); !ok || *in != `{"in":"w1"}` || item.Output != nil {
			t.Fatalf("input/output = %#v / %#v", item.Input, item.Output)
		}
		item = query(t, db, turbine.WorkflowQuery{IDs: []string{"w1"}, IncludeOutput: true}).Items[0]
		if out, ok := item.Output.(*string); !ok || *out != `"out1"` || item.Input != nil {
			t.Fatalf("input/output = %#v / %#v", item.Input, item.Output)
		}
	},
	"agrees with list workflows": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		listed, err := db.ListWorkflows(ctx, turbine.ListWorkflowsInput{SortAscending: true})
		if err != nil {
			t.Fatal(err)
		}
		wantIDs(t, listed, "w1", "w2", "w3", "w4", "w5")
		queried := query(t, db, turbine.WorkflowQuery{}).Items
		for i := range listed {
			if listed[i].ID != queried[i].ID || listed[i].Status != queried[i].Status || listed[i].Name != queried[i].Name ||
				listed[i].QueueName != queried[i].QueueName || !slices.Equal(listed[i].Tags, queried[i].Tags) {
				t.Fatalf("row %d differs: list %+v, query %+v", i, listed[i], queried[i])
			}
		}
	},
}

func counts(t *testing.T, db turbine.SystemDatabase, in turbine.CountWorkflowsInput) []turbine.WorkflowCount {
	t.Helper()
	got, err := db.CountWorkflows(ctx, in)
	if err != nil {
		t.Fatalf("CountWorkflows(%+v): %v", in, err)
	}
	return got
}

func countMap(rows []turbine.WorkflowCount) map[turbine.StatusType]int {
	m := map[turbine.StatusType]int{}
	for _, r := range rows {
		m[r.Status] += r.Count
	}
	return m
}

var countTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"group by status without bucket": func(t *testing.T, db turbine.SystemDatabase) {
		seedQuery(t, db)
		got := counts(t, db, turbine.CountWorkflowsInput{})
		want := []turbine.WorkflowCount{
			{Status: turbine.StatusCancelled, Count: 1},
			{Status: turbine.StatusEnqueued, Count: 1},
			{Status: turbine.StatusError, Count: 1},
			{Status: turbine.StatusPending, Count: 1},
			{Status: turbine.StatusSuccess, Count: 1},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("counts = %+v, want %+v", got, want)
		}
	},
	"empty database": func(t *testing.T, db turbine.SystemDatabase) {
		if got := counts(t, db, turbine.CountWorkflowsInput{BucketMs: 1000}); len(got) != 0 {
			t.Fatalf("counts = %+v", got)
		}
	},
	"filters": func(t *testing.T, db turbine.SystemDatabase) {
		base := seedQuery(t, db)
		if got := countMap(counts(t, db, turbine.CountWorkflowsInput{QueueName: "q1"})); len(got) != 2 || got[turbine.StatusSuccess] != 1 || got[turbine.StatusError] != 1 {
			t.Fatalf("queue q1 = %v", got)
		}
		if got := countMap(counts(t, db, turbine.CountWorkflowsInput{Names: []string{"Alpha", "Beta"}})); len(got) != 2 || got[turbine.StatusSuccess] != 1 || got[turbine.StatusEnqueued] != 1 {
			t.Fatalf("names = %v", got)
		}
		if got := countMap(counts(t, db, turbine.CountWorkflowsInput{Statuses: []turbine.StatusType{turbine.StatusError, turbine.StatusCancelled}})); len(got) != 2 {
			t.Fatalf("statuses = %v", got)
		}
		if got := countMap(counts(t, db, turbine.CountWorkflowsInput{Tag: "x"})); len(got) != 2 || got[turbine.StatusSuccess] != 1 || got[turbine.StatusError] != 1 {
			t.Fatalf("tag x = %v (a tag matches whole elements, so xy must not count)", got)
		}
		if got := countMap(counts(t, db, turbine.CountWorkflowsInput{CreatedFrom: base + 1000, CreatedTo: base + 3000})); len(got) != 2 || got[turbine.StatusError] != 1 || got[turbine.StatusEnqueued] != 1 {
			t.Fatalf("range = %v", got)
		}
	},
	"time buckets": func(t *testing.T, db turbine.SystemDatabase) {
		hour := int64(3_600_000)
		start := (time.Now().Add(-48*time.Hour).UnixMilli() / hour) * hour // aligned to an hour
		rows := []struct {
			id      string
			created int64
			st      turbine.StatusType
		}{
			{"a", start + 10, turbine.StatusSuccess},
			{"b", start + hour - 1, turbine.StatusSuccess},
			{"c", start + hour, turbine.StatusSuccess},
			{"d", start + hour + 5, turbine.StatusError},
			{"e", start + 3*hour + 7, turbine.StatusSuccess},
		}
		for _, r := range rows {
			s := status(r.id)
			s.CreatedAt = time.UnixMilli(r.created)
			insert(t, db, s)
			complete(t, db, r.id, r.st, nil, nil)
		}
		got := counts(t, db, turbine.CountWorkflowsInput{BucketMs: hour})
		want := []turbine.WorkflowCount{
			{Bucket: start, Status: turbine.StatusSuccess, Count: 2},
			{Bucket: start + hour, Status: turbine.StatusError, Count: 1},
			{Bucket: start + hour, Status: turbine.StatusSuccess, Count: 1},
			{Bucket: start + 3*hour, Status: turbine.StatusSuccess, Count: 1},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("buckets = %+v\nwant     %+v", got, want)
		}
		// Range and bucket combine; without a bucket every Bucket is 0.
		got = counts(t, db, turbine.CountWorkflowsInput{BucketMs: hour, CreatedFrom: start + hour, CreatedTo: start + 3*hour})
		if len(got) != 2 || got[0].Bucket != start+hour {
			t.Fatalf("ranged buckets = %+v", got)
		}
		for _, r := range counts(t, db, turbine.CountWorkflowsInput{}) {
			if r.Bucket != 0 {
				t.Fatalf("unbucketed row has bucket %d", r.Bucket)
			}
		}
		for _, r := range counts(t, db, turbine.CountWorkflowsInput{BucketMs: -5}) {
			if r.Bucket != 0 {
				t.Fatalf("negative bucket width must not bucket, got %d", r.Bucket)
			}
		}
	},
	"queue stats cover pending and enqueued": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, enqueued("a", "q"))
		insert(t, db, enqueued("b", "q"))
		insert(t, db, enqueued("other", "q2"))
		if got := dequeue(t, db, turbine.DequeueWorkflowsInput{QueueName: "q", Limit: 1}); len(got) != 1 {
			t.Fatal("expected a claim")
		}
		got := countMap(counts(t, db, turbine.CountWorkflowsInput{QueueName: "q"}))
		if got[turbine.StatusEnqueued] != 1 || got[turbine.StatusPending] != 1 || len(got) != 2 {
			t.Fatalf("counts = %v", got)
		}
	},
}

// recvStep reads the checkpoint of a recv step: nil when the step is not
// completed, else its output (empty = timeout).
func recvStep(t *testing.T, db turbine.SystemDatabase, wf string, fn int) *string {
	t.Helper()
	rec, err := db.CheckOperationExecution(ctx, turbine.CheckOperationExecutionInput{WorkflowUUID: wf, FunctionID: fn})
	if err != nil {
		t.Fatalf("CheckOperationExecution(%s, %d): %v", wf, fn, err)
	}
	if rec == nil {
		return nil
	}
	if rec.Output == nil {
		return ptr("")
	}
	return rec.Output
}

func stepRecord(t *testing.T, db turbine.SystemDatabase, wf string, fn int) turbine.StepRecord {
	t.Helper()
	steps, err := db.GetWorkflowSteps(ctx, turbine.GetWorkflowStepsInput{WorkflowID: wf})
	if err != nil {
		t.Fatalf("GetWorkflowSteps(%s): %v", wf, err)
	}
	for _, s := range steps {
		if s.FunctionID == fn {
			return s
		}
	}
	t.Fatalf("workflow %s has no step %d", wf, fn)
	return turbine.StepRecord{}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// durableRecvTests cover the guarantees of the durable Recv: the consumed
// message and the step checkpoint are written together, a timeout is
// checkpointed, and an interrupted wait resumes with only the time left.
var durableRecvTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"recv consumes the message and checkpoints it under the step id": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(`"a"`)})
		got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t"})
		if err != nil || got == nil || *got != `"a"` {
			t.Fatalf("Recv = %v, %v, want \"a\"", got, err)
		}
		if cp := recvStep(t, db, "wf-1", 1); cp == nil || *cp != `"a"` {
			t.Fatalf("checkpoint = %v, want \"a\"", cp)
		}
		if name := stepRecord(t, db, "wf-1", 1).FunctionName; name != "pt.recv" {
			t.Fatalf("function name = %q, want pt.recv", name)
		}
		if got, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 2, Topic: "t"}); got != nil {
			t.Fatalf("message must be consumed, next recv got %q", *got)
		}
	},
	"checkpoint replays the message and leaves later messages queued": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		for _, m := range []string{`"a"`, `"b"`} {
			_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(m)})
			time.Sleep(2 * time.Millisecond)
		}
		if got, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t"}); got == nil || *got != `"a"` {
			t.Fatalf("first = %v", got)
		}
		// The runtime replays from the checkpoint; reading it twice must not
		// touch the mailbox.
		for range 2 {
			if cp := recvStep(t, db, "wf-1", 1); cp == nil || *cp != `"a"` {
				t.Fatalf("replay = %v, want \"a\"", cp)
			}
		}
		if next, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 2, Topic: "t"}); err != nil || next == nil || *next != `"b"` {
			t.Fatalf("next step = %v, %v, want \"b\"", next, err)
		}
	},
	"timeout is checkpointed as empty output and a late message goes to the next step": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t", Timeout: 100 * time.Millisecond})
		if err != nil || got != nil {
			t.Fatalf("Recv = %v, %v, want nil, nil", got, err)
		}
		if cp := recvStep(t, db, "wf-1", 1); cp == nil || *cp != "" {
			t.Fatalf("timeout checkpoint = %v, want empty output", cp)
		}
		_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(`"late"`)})
		if cp := recvStep(t, db, "wf-1", 1); cp == nil || *cp != "" {
			t.Fatalf("timeout checkpoint changed to %v", cp)
		}
		if got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 2, Topic: "t"}); err != nil || got == nil || *got != `"late"` {
			t.Fatalf("next step = %v, %v, want the late message", got, err)
		}
	},
	"timeout <= 0 checks once and checkpoints the timeout": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		start := time.Now()
		if got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t"}); err != nil || got != nil {
			t.Fatalf("Recv = %v, %v, want nil, nil", got, err)
		}
		if time.Since(start) > time.Second {
			t.Fatal("Recv with no timeout must not wait")
		}
		if cp := recvStep(t, db, "wf-1", 1); cp == nil || *cp != "" {
			t.Fatalf("checkpoint = %v, want empty output", cp)
		}
	},
	"nil message is checkpointed as null, not as a timeout": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t"})
		if got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t"}); err != nil || got == nil || *got != "null" {
			t.Fatalf("Recv = %v, %v, want null", got, err)
		}
		if cp := recvStep(t, db, "wf-1", 1); cp == nil || *cp != "null" {
			t.Fatalf("checkpoint = %v, want null", cp)
		}
	},
	"cancelled wait leaves the step uncompleted": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		c, cancel := context.WithCancel(ctx)
		var err error
		done := await(func() {
			_, err = db.Recv(c, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t", Timeout: time.Minute})
		})
		notDone(t, done, "Recv")
		cancel()
		waitDone(t, done, "Recv")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if cp := recvStep(t, db, "wf-1", 1); cp != nil {
			t.Fatalf("cancelled wait must not checkpoint, got %q", *cp)
		}
	},
	"resumed wait only waits the time left": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		in := turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t", Timeout: 2 * time.Second}
		c, cancel := context.WithTimeout(ctx, time.Second)
		_, err := db.Recv(c, in)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("interrupted wait err = %v, want context.DeadlineExceeded", err)
		}
		start := time.Now()
		got, err := db.Recv(ctx, in)
		if err != nil || got != nil {
			t.Fatalf("resumed Recv = %v, %v, want a timeout", got, err)
		}
		if elapsed := time.Since(start); elapsed < 500*time.Millisecond || elapsed > 1700*time.Millisecond {
			t.Fatalf("resumed wait took %v, want about 1s (the time left)", elapsed)
		}
	},
	"wait resumed after its deadline times out at once": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		in := turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t", Timeout: 300 * time.Millisecond}
		c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		_, _ = db.Recv(c, in)
		cancel()
		time.Sleep(400 * time.Millisecond)
		start := time.Now()
		if got, err := db.Recv(ctx, in); err != nil || got != nil {
			t.Fatalf("resumed Recv = %v, %v, want a timeout", got, err)
		}
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("resumed wait took %v, want an immediate timeout", elapsed)
		}
		if cp := recvStep(t, db, "wf-1", 1); cp == nil || *cp != "" {
			t.Fatalf("checkpoint = %v, want the timeout", cp)
		}
	},
	"message sent while the wait was interrupted is delivered once": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		in := turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t", Timeout: 10 * time.Second}
		c, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		_, _ = db.Recv(c, in)
		cancel()
		_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(`"m"`)})
		if got, err := db.Recv(ctx, in); err != nil || got == nil || *got != `"m"` {
			t.Fatalf("resumed Recv = %v, %v, want \"m\"", got, err)
		}
		if got, _ := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 2, Topic: "t"}); got != nil {
			t.Fatalf("message delivered twice: %q", *got)
		}
	},
	"start of another unfinished step at the same id is not kept": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		if err := db.RecordOperationStart(ctx, turbine.RecordOperationStartInput{
			WorkflowUUID: "wf-1", FunctionID: 1, FunctionName: "other-step",
			StartedAt: time.Now().Add(-time.Hour).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: 1, Topic: "t", Timeout: 300 * time.Millisecond}); err != nil || got != nil {
			t.Fatalf("Recv = %v, %v, want a timeout", got, err)
		}
		if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
			t.Fatalf("returned after %v, want a fresh 300ms wait", elapsed)
		}
	},
	"concurrent receivers of different steps get distinct messages": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		for _, m := range []string{`"a"`, `"b"`} {
			_ = db.Send(ctx, turbine.SendInput{DestinationUUID: "wf-1", Topic: "t", Message: ptr(m)})
		}
		var mu sync.Mutex
		seen := map[string]bool{}
		var wg sync.WaitGroup
		for fid := 1; fid <= 2; fid++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := db.Recv(ctx, turbine.RecvInput{WorkflowUUID: "wf-1", FunctionID: fid, Topic: "t"})
				if err != nil || got == nil {
					t.Errorf("Recv step %d = %v, %v", fid, got, err)
					return
				}
				mu.Lock()
				seen[*got] = true
				mu.Unlock()
				if cp := recvStep(t, db, "wf-1", fid); cp == nil || *cp != *got {
					t.Errorf("step %d checkpoint = %v, want %s", fid, cp, *got)
				}
			}()
		}
		wg.Wait()
		if len(seen) != 2 {
			t.Fatalf("receivers saw %v, want two distinct messages", seen)
		}
	},
}

var stepEndTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"moves the end of a completed step later": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		recordStep(t, db, "wf-1", 1, "pt.sleep", ptr(`1`))
		ended := deref(stepRecord(t, db, "wf-1", 1).EndedAt)
		if err := db.RecordOperationEnd(ctx, "wf-1", 1, ended+60_000); err != nil {
			t.Fatal(err)
		}
		if got := deref(stepRecord(t, db, "wf-1", 1).EndedAt); got != ended+60_000 {
			t.Fatalf("ended_at = %d, want %d", got, ended+60_000)
		}
	},
	"an earlier end is ignored": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		recordStep(t, db, "wf-1", 1, "pt.sleep", ptr(`1`))
		ended := deref(stepRecord(t, db, "wf-1", 1).EndedAt)
		if err := db.RecordOperationEnd(ctx, "wf-1", 1, ended-60_000); err != nil {
			t.Fatal(err)
		}
		if got := deref(stepRecord(t, db, "wf-1", 1).EndedAt); got != ended {
			t.Fatalf("ended_at = %d, want unchanged %d", got, ended)
		}
	},
	"an uncompleted step is left alone": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		if err := db.RecordOperationStart(ctx, turbine.RecordOperationStartInput{
			WorkflowUUID: "wf-1", FunctionID: 1, FunctionName: "s", StartedAt: time.Now().UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordOperationEnd(ctx, "wf-1", 1, time.Now().Add(time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if got := deref(stepRecord(t, db, "wf-1", 1).EndedAt); got != 0 {
			t.Fatalf("ended_at = %d, want 0", got)
		}
		if cp := recvStep(t, db, "wf-1", 1); cp != nil {
			t.Fatal("step must still count as not executed")
		}
	},
	"unknown step is not an error": func(t *testing.T, db turbine.SystemDatabase) {
		if err := db.RecordOperationEnd(ctx, "nope", 1, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	},
}

func attempts(t *testing.T, db turbine.SystemDatabase, id string) int {
	t.Helper()
	res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: status(id)})
	if err != nil {
		t.Fatalf("InsertStatus(%s): %v", id, err)
	}
	return res.Attempts
}

var recoveryAttemptTests = map[string]func(*testing.T, turbine.SystemDatabase){
	"release undoes one attempt and stops at zero": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		base := attempts(t, db, "wf-1")
		if _, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: status("wf-1"), IncrementAttempts: true}); err != nil {
			t.Fatal(err)
		}
		if got := attempts(t, db, "wf-1"); got != base+1 {
			t.Fatalf("attempts = %d, want %d", got, base+1)
		}
		if err := db.ReleaseRecoveryAttempt(ctx, "wf-1"); err != nil {
			t.Fatal(err)
		}
		if got := attempts(t, db, "wf-1"); got != base {
			t.Fatalf("attempts after release = %d, want %d", got, base)
		}
		for range base + 2 {
			if err := db.ReleaseRecoveryAttempt(ctx, "wf-1"); err != nil {
				t.Fatal(err)
			}
		}
		if got := attempts(t, db, "wf-1"); got != 0 {
			t.Fatalf("attempts = %d, want 0 (never negative)", got)
		}
	},
	"repeated restarts do not reach the dead letter queue": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		for i := range 10 {
			res, err := db.InsertStatus(ctx, turbine.InsertStatusInput{Status: status("wf-1"), IncrementAttempts: true, MaxRetries: 3})
			if err != nil {
				t.Fatalf("recovery %d: %v", i, err)
			}
			if res.Status != turbine.StatusPending {
				t.Fatalf("recovery %d: status %s, want PENDING", i, res.Status)
			}
			if err := db.ReleaseRecoveryAttempt(ctx, "wf-1"); err != nil {
				t.Fatal(err)
			}
		}
	},
	"only a pending workflow is released": func(t *testing.T, db turbine.SystemDatabase) {
		insert(t, db, status("wf-1"))
		_, _ = db.InsertStatus(ctx, turbine.InsertStatusInput{Status: status("wf-1"), IncrementAttempts: true})
		complete(t, db, "wf-1", turbine.StatusSuccess, ptr(`1`), nil)
		before := attempts(t, db, "wf-1")
		if err := db.ReleaseRecoveryAttempt(ctx, "wf-1"); err != nil {
			t.Fatal(err)
		}
		if got := attempts(t, db, "wf-1"); got != before {
			t.Fatalf("attempts = %d, want unchanged %d", got, before)
		}
	},
	"unknown workflow is not an error": func(t *testing.T, db turbine.SystemDatabase) {
		if err := db.ReleaseRecoveryAttempt(ctx, "nope"); err != nil {
			t.Fatal(err)
		}
	},
}
