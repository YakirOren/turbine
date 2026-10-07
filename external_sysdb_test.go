package turbine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/filesystem"
)

// setupExternalRuntime returns a runtime whose workflow state lives in a
// second SQLite database, standing in for an external SystemDatabase: the
// workflow tables of the PocketBase app of the runtime stay empty.
func setupExternalRuntime(t *testing.T, sender ProductSender) (*Runtime, SystemDatabase) {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	extApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(extApp.Cleanup)

	db := NewSQLiteSystemDatabase(extApp)
	rt := NewRuntime(app, Config{AllowPrivateAddresses: true, ProductSender: sender, SystemDatabase: db})
	return rt, db
}

func countRows(t *testing.T, app core.App, table string) int {
	t.Helper()
	var n int
	if err := app.DB().NewQuery("SELECT COUNT(*) FROM " + table).Row(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSendProductWithExternalSystemDatabase(t *testing.T) {
	sender := &mockProductSender{}
	rt, db := setupExternalRuntime(t, sender)

	myWF := func(ctx Context, input string) (string, error) {
		_, err := Do(ctx, func(ctx context.Context) (any, error) {
			return nil, SendProduct(ctx, "report.pdf", strings.NewReader("fake pdf data"), map[string]any{"key": "value"})
		}, WithStepName("make-report"))
		if err != nil {
			return "", err
		}
		return "done", nil
	}
	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	handle, err := Run(rt, myWF, "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}

	// The workflow row is in the external database only.
	for _, table := range []string{collectionStatus, collectionOperationOutputs, collectionNotifications, collectionWorkflowEvents, collectionKV} {
		if n := countRows(t, rt.app, table); n != 0 {
			t.Fatalf("%s has %d rows in PocketBase, want 0", table, n)
		}
	}
	if _, err := db.GetWorkflowSteps(context.Background(), GetWorkflowStepsInput{WorkflowID: handle.GetWorkflowID()}); err != nil {
		t.Fatal(err)
	}

	records, err := rt.app.FindRecordsByFilter(collectionProducts, "file_name = 'report.pdf'", "", 1, 0)
	if err != nil || len(records) != 1 {
		t.Fatalf("products = %d, err %v, want 1", len(records), err)
	}
	rec := records[0]
	if rec.GetString("workflow_id") != handle.GetWorkflowID() {
		t.Fatalf("workflow_id = %q, want %q", rec.GetString("workflow_id"), handle.GetWorkflowID())
	}
	if rec.GetString("function_name") != "make-report" {
		t.Fatalf("function_name = %q, want the step name from the system database", rec.GetString("function_name"))
	}
	if rec.GetString("status") != "sent" || !sender.called {
		t.Fatalf("status = %q, sender called = %v", rec.GetString("status"), sender.called)
	}
	if rec.GetString("file") == "" || rec.GetInt("size") != len("fake pdf data") {
		t.Fatalf("file = %q, size = %d", rec.GetString("file"), rec.GetInt("size"))
	}
}

func TestSaveProductStillValidates(t *testing.T) {
	rt, _ := setupExternalRuntime(t, nil)
	col, err := rt.app.FindCollectionByNameOrId(collectionProducts)
	if err != nil {
		t.Fatal(err)
	}

	// Unknown workflow ids are fine (they live in the external database) ...
	ok := core.NewRecord(col)
	ok.Set("workflow_id", "external-wf")
	ok.Set("file_name", "a.txt")
	ok.Set("status", "stored")
	if err := saveProduct(rt.app, ok); err != nil {
		t.Fatalf("saveProduct: %v", err)
	}

	// ... but every other rule still applies.
	for name, mutate := range map[string]func(*core.Record){
		"empty workflow id": func(r *core.Record) { r.Set("workflow_id", "") },
		"empty file name":   func(r *core.Record) { r.Set("file_name", "") },
		"empty status":      func(r *core.Record) { r.Set("status", "") },
	} {
		rec := core.NewRecord(col)
		rec.Set("workflow_id", "external-wf")
		rec.Set("file_name", "b.txt")
		rec.Set("status", "stored")
		mutate(rec)
		if err := saveProduct(rt.app, rec); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}

func newProduct(t *testing.T, rt *Runtime, workflowID, fileName string) *core.Record {
	t.Helper()
	col, err := rt.app.FindCollectionByNameOrId(collectionProducts)
	if err != nil {
		t.Fatal(err)
	}
	rec := core.NewRecord(col)
	rec.Set("workflow_id", workflowID)
	rec.Set("file_name", fileName)
	rec.Set("status", "stored")
	f, err := filesystem.NewFileFromBytes([]byte("data"), fileName)
	if err != nil {
		t.Fatal(err)
	}
	rec.Set("file", f)
	if err := saveProduct(rt.app, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func productFileExists(t *testing.T, rt *Runtime, rec *core.Record) bool {
	t.Helper()
	fsys, err := rt.app.NewFilesystem()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fsys.Close() }()
	ok, err := fsys.Exists(rec.BaseFilesPath() + "/" + rec.GetString("file"))
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestGarbageCollectPrunesOrphanProducts(t *testing.T) {
	rt, db := setupExternalRuntime(t, nil)
	ctx := context.Background()

	// A finished workflow still alive in the external database.
	if _, err := db.InsertStatus(ctx, InsertStatusInput{Status: Status{
		ID: "alive", Name: "wf", Status: StatusPending, ExecutorID: "local", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}}); err != nil {
		t.Fatal(err)
	}
	// A finished workflow that GC removes from the external database.
	if _, err := db.InsertStatus(ctx, InsertStatusInput{Status: Status{
		ID: "collected", Name: "wf", Status: StatusPending, ExecutorID: "local", CreatedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now(),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateWorkflowOutcome(ctx, UpdateWorkflowOutcomeInput{WorkflowID: "collected", Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}

	collected := newProduct(t, rt, "collected", "collected.txt")
	orphan := newProduct(t, rt, "never-existed", "orphan.txt")
	alive := newProduct(t, rt, "alive", "alive.txt")
	if !productFileExists(t, rt, orphan) {
		t.Fatal("product file was not stored")
	}

	time.Sleep(120 * time.Millisecond)
	recent := newProduct(t, rt, "never-existed", "recent.txt") // newer than the cutoff
	rt.config.GCRetention = 60 * time.Millisecond
	if err := rt.GarbageCollect(); err != nil {
		t.Fatalf("GarbageCollect: %v", err)
	}

	gone := func(rec *core.Record) bool {
		_, err := rt.app.FindRecordById(collectionProducts, rec.Id)
		return err != nil
	}
	if !gone(collected) || !gone(orphan) {
		t.Fatal("products of removed workflows must be pruned")
	}
	// PocketBase removes stored files in a background goroutine after the
	// record delete commits, so wait for it instead of checking once.
	deadline := time.Now().Add(5 * time.Second)
	for productFileExists(t, rt, orphan) || productFileExists(t, rt, collected) {
		if time.Now().After(deadline) {
			t.Fatal("stored files of pruned products must be deleted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gone(alive) || !productFileExists(t, rt, alive) {
		t.Fatal("products of existing workflows must be kept")
	}
	if gone(recent) {
		t.Fatal("products newer than the cutoff must be kept")
	}
}

func TestGarbageCollectKeepsProductsOfBuiltInDatabase(t *testing.T) {
	// With the built-in database the cascade is part of the workflow GC and
	// the extra pruning pass must not run (or break anything).
	rt, cleanup := setupRuntime(t)
	defer cleanup()
	rt.config.GCRetention = time.Hour
	if err := rt.GarbageCollect(); err != nil {
		t.Fatal(err)
	}
}

func TestCancelWithExternalSystemDatabase(t *testing.T) {
	rt, _ := setupExternalRuntime(t, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	myWF := func(ctx Context, input string) (string, error) {
		close(started)
		<-release
		return "done", nil
	}
	Register(rt, myWF)
	if err := rt.Launch(); err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()

	handle, err := Run(rt, myWF, "x")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := rt.Cancel(handle.GetWorkflowID()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	close(release)
	st, err := rt.GetWorkflow(handle.GetWorkflowID())
	if err != nil || st.Status != StatusCancelled {
		t.Fatalf("GetWorkflow = %+v, %v, want CANCELLED", st, err)
	}
	if n := countRows(t, rt.app, collectionStatus); n != 0 {
		t.Fatalf("%d status rows in PocketBase, want 0", n)
	}
}

func TestRuntimeAdminHelpers(t *testing.T) {
	rt, _ := setupExternalRuntime(t, nil)
	ctx := context.Background()

	if _, err := rt.GetWorkflow("missing"); !hasErrorCode(err, ErrWorkflowNotFound) {
		t.Fatalf("GetWorkflow(missing) = %v, want ErrWorkflowNotFound", err)
	}

	for _, bad := range []SetKVInput{
		{Key: "", Value: ptrTo(`1`)},
		{Key: "k"},
		{Key: "k", Value: ptrTo(``)},
		{Key: "k", Value: ptrTo(`{broken`)},
		{Key: "k", Value: ptrTo(`1`), Schema: ptrTo(`{broken`)},
	} {
		if err := rt.KVSetEntry(ctx, bad); err == nil {
			t.Errorf("KVSetEntry(%+v) must fail", bad)
		}
	}
	if err := rt.KVSetEntry(ctx, SetKVInput{Key: "k", Value: ptrTo(`{"a":1}`), Schema: ptrTo(`{"type":"object"}`)}); err != nil {
		t.Fatal(err)
	}
	page, err := rt.ListKV(ctx, ListKVInput{Key: "k"})
	if err != nil || page.Total != 1 || *page.Items[0].Schema != `{"type":"object"}` {
		t.Fatalf("ListKV = %+v, %v", page, err)
	}
	got, ok, err := KVGet[map[string]int](rt, ctx, "k")
	if err != nil || !ok || got["a"] != 1 {
		t.Fatalf("KVGet = %v, %v, %v", got, ok, err)
	}
}

func ptrTo[T any](v T) *T { return &v }

func hasErrorCode(err error, code ErrorCode) bool {
	e, ok := err.(*Error)
	return ok && e.Code == code
}

func TestRuntimeDeleteWorkflowRemovesProducts(t *testing.T) {
	check := func(t *testing.T, rt *Runtime) {
		ctx := context.Background()
		insert := func(id string, st StatusType) {
			t.Helper()
			if _, err := rt.systemDB.InsertStatus(ctx, InsertStatusInput{Status: Status{
				ID: id, Name: "wf", Status: StatusPending, ExecutorID: "local", CreatedAt: time.Now(), UpdatedAt: time.Now(),
			}}); err != nil {
				t.Fatal(err)
			}
			if st != StatusPending {
				if err := rt.systemDB.UpdateWorkflowOutcome(ctx, UpdateWorkflowOutcomeInput{WorkflowID: id, Status: st}); err != nil {
					t.Fatal(err)
				}
			}
		}
		insert("done", StatusSuccess)
		insert("active", StatusPending)
		doneProduct := newProduct(t, rt, "done", "done.txt")
		activeProduct := newProduct(t, rt, "active", "active.txt")

		if err := rt.DeleteWorkflow(ctx, "missing"); !errors.Is(err, &Error{Code: ErrWorkflowNotFound}) {
			t.Fatalf("missing: %v", err)
		}
		if err := rt.DeleteWorkflow(ctx, "active"); !errors.Is(err, &Error{Code: ErrWorkflowActive}) {
			t.Fatalf("active: %v", err)
		}
		if _, err := rt.app.FindRecordById(collectionProducts, activeProduct.Id); err != nil {
			t.Fatal("product of a refused workflow must be kept")
		}
		if err := rt.DeleteWorkflow(ctx, "done"); err != nil {
			t.Fatalf("DeleteWorkflow: %v", err)
		}
		if _, err := rt.GetWorkflow("done"); !errors.Is(err, &Error{Code: ErrWorkflowNotFound}) {
			t.Fatalf("workflow still exists: %v", err)
		}
		if _, err := rt.app.FindRecordById(collectionProducts, doneProduct.Id); err == nil {
			t.Fatal("product must be deleted")
		}
		deadline := time.Now().Add(5 * time.Second)
		for productFileExists(t, rt, doneProduct) {
			if time.Now().After(deadline) {
				t.Fatal("stored file must be deleted")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !productFileExists(t, rt, activeProduct) {
			t.Fatal("other product files must be kept")
		}
	}
	t.Run("built-in", func(t *testing.T) {
		rt, cleanup := setupRuntime(t)
		defer cleanup()
		check(t, rt)
	})
	t.Run("external", func(t *testing.T) {
		rt, _ := setupExternalRuntime(t, nil)
		check(t, rt)
	})
}
