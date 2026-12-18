package turbine

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestSetValueAndGetValue(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	producer := func(ctx Context, _ string) (string, error) {
		if err := SetValue(ctx, "status", "ready"); err != nil {
			return "", err
		}
		return "produced", nil
	}

	consumer := func(ctx Context, targetID string) (string, error) {
		val, err := GetValue[string](ctx, targetID, "status", 5*time.Second)
		if err != nil {
			return "", err
		}
		return val, nil
	}

	Register(rt, producer)
	Register(rt, consumer)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	// Run producer first
	ph, err := Run(rt, producer, "", WithID("producer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ph.GetResult(); err != nil {
		t.Fatalf("producer failed: %v", err)
	}

	// Run consumer that reads producer's value
	ch, err := Run(rt, consumer, "producer-1", WithID("consumer-1"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := ch.GetResult()
	if err != nil {
		t.Fatalf("consumer failed: %v", err)
	}
	if result != "ready" {
		t.Fatalf("expected 'ready', got %q", result)
	}
}

func TestGetValueTimeoutWorkflow(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	myWF := func(ctx Context, _ string) (string, error) {
		val, err := GetValue[string](ctx, "nonexistent-wf", "key", 50*time.Millisecond)
		if err != nil {
			return "", err
		}
		return val, nil
	}

	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	handle, err := Run(rt, myWF, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := handle.GetResult()
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if result != "" {
		t.Fatalf("expected empty string for timed out GetValue, got %q", result)
	}
}

func TestPause(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	myWF := func(ctx Context, _ string) (string, error) {
		if err := Pause(ctx, 50*time.Millisecond); err != nil {
			return "", err
		}
		return "done", nil
	}

	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	start := time.Now()
	handle, err := Run(rt, myWF, "", WithID("pause-test"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := handle.GetResult()
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 50*time.Millisecond {
		t.Fatalf("expected at least 50ms elapsed, got %v", elapsed)
	}
	if result != "done" {
		t.Fatalf("expected 'done', got %q", result)
	}

	// Verify pt.sleep step was recorded
	steps, err := rt.Steps(handle.GetWorkflowID())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range steps {
		if s.FunctionName == "pt.sleep" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected pt.sleep step to be recorded")
	}
}

func TestSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, cleanup := setupRuntime(t)
		defer cleanup()

		myWF := func(ctx Context, _ string) (string, error) {
			if err := Sleep(ctx, time.Hour); err != nil {
				return "", err
			}
			return "done", nil
		}

		Register(rt, myWF)
		if err := rt.Launch(); err != nil {
			t.Fatal(err)
		}
		defer rt.Shutdown()

		start := time.Now()
		handle, err := Run(rt, myWF, "", WithID("sleep-test"))
		if err != nil {
			t.Fatal(err)
		}
		result, err := handle.GetResult()
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed < time.Hour {
			t.Fatalf("expected at least an hour elapsed, got %v", elapsed)
		}
		if result != "done" {
			t.Fatalf("expected 'done', got %q", result)
		}

		steps, err := rt.Steps(handle.GetWorkflowID())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range steps {
			if s.FunctionName == "pt.sleep" {
				if d := time.Duration(s.EndedAt-s.StartedAt) * time.Millisecond; d != time.Hour {
					t.Fatalf("expected pt.sleep to span the hour, got %v", d)
				}
				return
			}
		}
		t.Fatal("expected pt.sleep step to be recorded")
	})
}

func TestRecvReportsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, cleanup := setupRuntime(t)
		defer cleanup()

		myWF := func(ctx Context, _ string) (string, error) {
			first, ok, err := Recv[string](ctx, "t", time.Minute)
			if err != nil {
				return "", err
			}
			if ok {
				return "", fmt.Errorf("expected a timeout, got %q", first)
			}
			second, ok, err := Recv[string](ctx, "t", time.Hour)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", fmt.Errorf("expected a message after the timeout")
			}
			return second, nil
		}

		Register(rt, myWF)
		if err := rt.Launch(); err != nil {
			t.Fatal(err)
		}
		defer rt.Shutdown()

		handle, err := Run(rt, myWF, "", WithID("recv-ok"))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		if err := rt.SendToWorkflow("recv-ok", "hello", "t"); err != nil {
			t.Fatal(err)
		}
		result, err := handle.GetResult()
		if err != nil {
			t.Fatal(err)
		}
		if result != "hello" {
			t.Fatalf("expected 'hello', got %q", result)
		}
	})
}

func TestRecvReceivesNilMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, cleanup := setupRuntime(t)
		defer cleanup()

		receiver := func(ctx Context, _ string) (string, error) {
			got := ""
			for range 2 {
				msg, ok, err := Recv[*string](ctx, "nil", time.Hour)
				if err != nil {
					return "", err
				}
				if !ok {
					return "", fmt.Errorf("nil message reported as a timeout")
				}
				if msg != nil {
					return "", fmt.Errorf("expected a nil message, got %q", *msg)
				}
				got += "nil;"
			}
			return got, nil
		}
		sender := func(ctx Context, target string) (string, error) {
			var none *string
			return "sent", Send(ctx, target, none, "nil")
		}

		Register(rt, receiver)
		Register(rt, sender)
		if err := rt.Launch(); err != nil {
			t.Fatal(err)
		}
		defer rt.Shutdown()

		handle, err := Run(rt, receiver, "", WithID("recv-nil"))
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.SendToWorkflow("recv-nil", nil, "nil"); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(rt, sender, "recv-nil", WithID("send-nil")); err != nil {
			t.Fatal(err)
		}
		result, err := handle.GetResult()
		if err != nil {
			t.Fatal(err)
		}
		if result != "nil;nil;" {
			t.Fatalf("expected both nil messages, got %q", result)
		}
	})
}

func TestSleepUntilPastTargetKeepsStepOrdered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, cleanup := setupRuntime(t)
		defer cleanup()

		myWF := func(ctx Context, _ string) (string, error) {
			return "done", SleepUntil(ctx, time.Now().Add(-time.Hour))
		}
		Register(rt, myWF)
		if err := rt.Launch(); err != nil {
			t.Fatal(err)
		}
		defer rt.Shutdown()

		handle, err := Run(rt, myWF, "", WithID("sleep-until-past"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := handle.GetResult(); err != nil {
			t.Fatal(err)
		}
		steps, err := rt.Steps(handle.GetWorkflowID())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range steps {
			if s.FunctionName == "pt.sleep" {
				if s.EndedAt < s.StartedAt {
					t.Fatalf("expected the step to end after it started, got %d < %d", s.EndedAt, s.StartedAt)
				}
				return
			}
		}
		t.Fatal("expected pt.sleep step to be recorded")
	})
}

func TestSleepUntil(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, cleanup := setupRuntime(t)
		defer cleanup()

		target := time.Now().Add(2 * time.Hour)
		myWF := func(ctx Context, _ string) (string, error) {
			if err := SleepUntil(ctx, target); err != nil {
				return "", err
			}
			if err := SleepUntil(ctx, target.Add(-time.Hour)); err != nil {
				return "", err
			}
			return "done", nil
		}

		Register(rt, myWF)
		if err := rt.Launch(); err != nil {
			t.Fatal(err)
		}
		defer rt.Shutdown()

		handle, err := Run(rt, myWF, "", WithID("sleep-until"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := handle.GetResult(); err != nil {
			t.Fatal(err)
		}
		if !time.Now().Equal(target) {
			t.Fatalf("expected to wake at %v and not sleep for a past time, woke at %v", target, time.Now())
		}
	})
}

func TestSleepOutsideWorkflow(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	err := Sleep(rt.NewContext(context.Background()), time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "Sleep must be called within a workflow") {
		t.Fatalf("expected outside-workflow error, got %v", err)
	}
}

func TestCancel(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	started := make(chan struct{})
	myWF := func(ctx Context, _ string) (string, error) {
		close(started)
		// Block until cancelled
		<-ctx.Done()
		return "", ctx.Err()
	}

	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	handle, err := Run(rt, myWF, "", WithID("cancel-test"), WithTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}

	// Wait for workflow to actually start
	<-started

	if err := rt.Cancel("cancel-test"); err != nil {
		t.Fatalf("cancel failed: %v", err)
	}

	// Poll for status since cancellation is async
	dl := time.Now().Add(3 * time.Second)
	for time.Now().Before(dl) {
		status, err := handle.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Status == StatusCancelled {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("workflow was not cancelled within timeout")
}

func TestCancelAndResume(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	started := make(chan struct{}, 1)
	myWF := func(ctx Context, _ string) (string, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return "", ctx.Err()
	}

	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	handle, err := Run(rt, myWF, "", WithID("cancel-resume-test"))
	if err != nil {
		t.Fatal(err)
	}

	<-started

	// Cancel the running workflow
	if err := rt.Cancel("cancel-resume-test"); err != nil {
		t.Fatalf("cancel failed: %v", err)
	}

	// Wait for cancellation
	var status Status
	dl := time.Now().Add(3 * time.Second)
	for time.Now().Before(dl) {
		var err error
		status, err = handle.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Status == StatusCancelled {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status.Status != StatusCancelled {
		t.Fatalf("workflow was not cancelled within timeout, got %s", status.Status)
	}

	// Resume the cancelled workflow, status should move to ENQUEUED
	if err := rt.Resume("cancel-resume-test"); err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	status, err = handle.GetStatus()
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != StatusEnqueued && status.Status != StatusPending {
		t.Fatalf("expected ENQUEUED or PENDING after resume, got %s", status.Status)
	}
}

func TestList(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	fastWF := func(ctx Context, input string) (string, error) {
		return "result:" + input, nil
	}

	Register(rt, fastWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	// Run two workflows
	h1, err := Run(rt, fastWF, "a", WithID("list-a"))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := Run(rt, fastWF, "b", WithID("list-b"))
	if err != nil {
		t.Fatal(err)
	}

	// Wait for completion
	if _, err := h1.GetResult(); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.GetResult(); err != nil {
		t.Fatal(err)
	}

	// List by status
	results, err := rt.List(WithStatus(StatusSuccess))
	if err != nil {
		t.Fatal(err)
	}
	if len(results) < 2 {
		t.Fatalf("expected at least 2 successful workflows, got %d", len(results))
	}

	// List by workflow ID
	results, err = rt.List(WithWorkflowIDs("list-a"))
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result for ID filter, got %d", len(results))
	}
	if results[0].ID != "list-a" {
		t.Fatalf("expected ID 'list-a', got %q", results[0].ID)
	}

	// List with limit
	results, err = rt.List(WithStatus(StatusSuccess), WithLimit(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result with limit, got %d", len(results))
	}
}

func TestDoAsync(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	myWF := func(ctx Context, _ string) (int, error) {
		ch1, err := DoAsync(ctx, func(ctx context.Context) (int, error) {
			return 10, nil
		}, WithStepName("step1"))
		if err != nil {
			return 0, err
		}

		ch2, err := DoAsync(ctx, func(ctx context.Context) (int, error) {
			return 20, nil
		}, WithStepName("step2"))
		if err != nil {
			return 0, err
		}

		r1 := <-ch1
		if r1.Err != nil {
			return 0, r1.Err
		}
		r2 := <-ch2
		if r2.Err != nil {
			return 0, r2.Err
		}

		return r1.Result + r2.Result, nil
	}

	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	handle, err := Run(rt, myWF, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := handle.GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if result != 30 {
		t.Fatalf("expected 30, got %d", result)
	}
}

// TestRecvIsDurableAcrossReplay checks that a replayed workflow returns the
// checkpointed message and timeout without waiting or consuming messages that
// arrived after the checkpoints.
func TestRecvIsDurableAcrossReplay(t *testing.T) {
	rt, cleanup := setupRuntime(t)
	defer cleanup()

	type outcome struct {
		first, second string
		gotSecond     bool
		took          time.Duration
	}
	var runs atomic.Int32
	outcomes := make(chan outcome, 4)
	release := make(chan struct{})
	exited := make(chan struct{})
	myWF := func(ctx Context, _ string) (string, error) {
		run := runs.Add(1)
		start := time.Now()
		first, _, err := Recv[string](ctx, "t", 5*time.Second)
		if err != nil {
			return "", err
		}
		second, gotSecond, err := Recv[string](ctx, "t", 300*time.Millisecond)
		if err != nil {
			return "", err
		}
		outcomes <- outcome{first, second, gotSecond, time.Since(start)}
		if run == 1 {
			// Park until the test cancels the workflow, then let the next step
			// observe the cancellation: the run ends the way a crash would.
			defer close(exited)
			<-release
			_, err := Do(ctx, func(context.Context) (string, error) { return "", nil })
			return "", err
		}
		return "done", nil
	}
	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	const wfID = "recv-durable"
	handle, err := Run(rt, myWF, "", WithID(wfID))
	if err != nil {
		t.Fatal(err)
	}
	send := func(msg string) {
		t.Helper()
		if err := rt.systemDB.Send(context.Background(), SendInput{DestinationUUID: wfID, Topic: "t", Message: &msg}); err != nil {
			t.Fatal(err)
		}
	}
	send(`"a"`)
	if got := <-outcomes; got.first != "a" || got.gotSecond {
		t.Fatalf("first run = %+v, want a and timeout", got)
	}

	if err := rt.Cancel(wfID); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, handle, StatusCancelled)
	close(release)
	<-exited
	time.Sleep(100 * time.Millisecond) // let the runtime release the workflow id
	send(`"b"`)                        // arrives after the checkpoints; a replay must not take it
	if err := rt.Resume(wfID); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-outcomes:
		if got.first != "a" || got.gotSecond {
			t.Fatalf("replay = %+v, want the checkpointed a and timeout", got)
		}
		if got.took > 200*time.Millisecond {
			t.Fatalf("replay took %v, must not wait for the timeouts", got.took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("replay did not run")
	}
	rest, err := rt.systemDB.Recv(context.Background(), RecvInput{WorkflowUUID: wfID, FunctionID: 99, Topic: "t"})
	if err != nil || rest == nil || *rest != `"b"` {
		t.Fatalf("late message = %v, %v, a replay must not consume it", rest, err)
	}
}

func waitForStatus(t *testing.T, h Handle[string], want StatusType) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st, err := h.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if st.Status == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("workflow did not reach %s", want)
}
