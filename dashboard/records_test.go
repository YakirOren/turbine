package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/YakirOren/turbine"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

// testEnv serves the dashboard API of a runtime whose workflow state lives in
// an external SystemDatabase (a second SQLite database), so the tests also
// prove that nothing reads execution state from the PocketBase tables.
type testEnv struct {
	t     *testing.T
	app   *tests.TestApp
	db    turbine.SystemDatabase
	mux   http.Handler
	token string
}

func newTestEnv(t *testing.T) *testEnv {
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

	db := turbine.NewSQLiteSystemDatabase(extApp)
	rt := turbine.NewRuntime(app, turbine.Config{SystemDatabase: db})
	Mount(app, rt)

	superusers, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		t.Fatal(err)
	}
	su := core.NewRecord(superusers)
	su.SetEmail("admin@example.com")
	su.SetPassword("1234567890")
	if err := app.Save(su); err != nil {
		t.Fatal(err)
	}
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}

	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	env := &testEnv{t: t, app: app, db: db, token: token}
	serveEvent := &core.ServeEvent{App: app, Router: router}
	err = app.OnServe().Trigger(serveEvent, func(e *core.ServeEvent) error {
		env.mux, err = e.Router.BuildMux()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *testEnv) request(method, url, body string, authed bool) (int, []byte) {
	e.t.Helper()
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if authed {
		req.Header.Set("Authorization", e.token)
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// call issues an authenticated request and decodes a JSON object response.
func (e *testEnv) call(method, url, body string, wantStatus int) map[string]any {
	e.t.Helper()
	status, raw := e.request(method, url, body, true)
	if status != wantStatus {
		e.t.Fatalf("%s %s = %d, want %d: %s", method, url, status, wantStatus, raw)
	}
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			e.t.Fatalf("%s %s: invalid JSON %q: %v", method, url, raw, err)
		}
	}
	return out
}

func itemIDs(t *testing.T, resp map[string]any) []string {
	t.Helper()
	items, _ := resp["items"].([]any)
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i], _ = it.(map[string]any)["id"].(string)
	}
	return ids
}

func equalIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func (e *testEnv) wantIDs(url string, want ...string) map[string]any {
	e.t.Helper()
	resp := e.call(http.MethodGet, url, "", http.StatusOK)
	if got := itemIDs(e.t, resp); !equalIDs(got, want...) {
		e.t.Fatalf("GET %s ids = %v, want %v", url, got, want)
	}
	return resp
}

func ptr[T any](v T) *T { return &v }

// seed inserts four workflows with distinct names, statuses, tags, queues and creation times.
//
//	w1 Alpha   SUCCESS   tags [a]    queue q1  created base
//	w2 Beta    ERROR     tags [a,b]  queue q1  created base+1000, parent w1
//	w3 Gamma   ENQUEUED  tags []     queue q2  created base+2000
//	w4 Alpine  PENDING   tags [b]    -         created base+3000
func (e *testEnv) seed() (base int64) {
	e.t.Helper()
	base = time.Now().Add(-48 * time.Hour).Truncate(time.Hour).UnixMilli()
	rows := []turbine.Status{
		{ID: "w1", Name: "Alpha", Tags: []string{"a"}, QueueName: "q1", Summary: "first"},
		{ID: "w2", Name: "Beta", Tags: []string{"a", "b"}, QueueName: "q1", ParentWorkflowID: "w1"},
		{ID: "w3", Name: "Gamma", Status: turbine.StatusEnqueued, QueueName: "q2"},
		{ID: "w4", Name: "Alpine", Tags: []string{"b"}},
	}
	for i, s := range rows {
		if s.Status == "" {
			s.Status = turbine.StatusPending
		}
		s.ExecutorID = "exec-1"
		s.ApplicationVersion = "v1"
		s.CreatedAt = time.UnixMilli(base + int64(i)*1000)
		s.UpdatedAt = s.CreatedAt
		s.Input = `{"n":` + string(rune('1'+i)) + `}`
		if _, err := e.db.InsertStatus(ctxBG, turbine.InsertStatusInput{Status: s}); err != nil {
			e.t.Fatal(err)
		}
	}
	for id, st := range map[string]turbine.StatusType{"w1": turbine.StatusSuccess, "w2": turbine.StatusError} {
		out, msg := ptr(`{"ok":true}`), (*string)(nil)
		if st == turbine.StatusError {
			out, msg = nil, ptr("it broke")
		}
		if err := e.db.UpdateWorkflowOutcome(ctxBG, turbine.UpdateWorkflowOutcomeInput{WorkflowID: id, Status: st, Output: out, ErrorMsg: msg}); err != nil {
			e.t.Fatal(err)
		}
	}
	return base
}

func TestWorkflowEndpointsRequireSuperuser(t *testing.T) {
	env := newTestEnv(t)
	for _, url := range []string{"/api/pt/workflows", "/api/pt/workflows/x", "/api/pt/kv", "/api/pt/kv/x"} {
		if status, _ := env.request(http.MethodGet, url, "", false); status != http.StatusUnauthorized && status != http.StatusForbidden {
			t.Fatalf("GET %s without auth = %d", url, status)
		}
	}
}

func TestListWorkflowsRecordShape(t *testing.T) {
	env := newTestEnv(t)
	env.seed()

	resp := env.wantIDs("/api/pt/workflows?sort=created_at_epoch_ms", "w1", "w2", "w3", "w4")
	if resp["page"] != float64(1) || resp["perPage"] != float64(30) || resp["totalItems"] != float64(4) || resp["totalPages"] != float64(1) {
		t.Fatalf("envelope = %v", resp)
	}

	var w2 map[string]any
	for _, it := range resp["items"].([]any) {
		if rec := it.(map[string]any); rec["id"] == "w2" {
			w2 = rec
		}
	}
	for _, field := range []string{
		"id", "collectionName", "status", "name", "inputs", "output", "error", "executor_id", "application_version",
		"application_id", "recovery_attempts", "created_at_epoch_ms", "updated_at_epoch_ms", "queue_name",
		"queue_partition_key", "deduplication_id", "priority", "workflow_timeout_ms", "workflow_deadline_epoch_ms",
		"owner_xid", "parent_function_id", "app_status", "app_status_color", "forked_from_workflow_id",
		"parent_workflow_id", "tags", "summary",
	} {
		if _, ok := w2[field]; !ok {
			t.Errorf("record is missing %q: %v", field, w2)
		}
	}
	if w2["collectionName"] != "pt_workflow_status" || w2["status"] != "ERROR" || w2["name"] != "Beta" ||
		w2["error"] != "it broke" || w2["parent_workflow_id"] != "w1" || w2["queue_name"] != "q1" ||
		w2["executor_id"] != "exec-1" || w2["application_version"] != "v1" {
		t.Fatalf("w2 = %v", w2)
	}
	if tags, _ := w2["tags"].([]any); len(tags) != 2 || tags[0] != "a" {
		t.Fatalf("tags must be a JSON array, got %#v", w2["tags"])
	}
	if w2["created_at_epoch_ms"].(float64) == 0 || w2["updated_at_epoch_ms"].(float64) == 0 {
		t.Fatalf("timestamps missing: %v", w2)
	}
	// Inputs and outputs stay out of lists unless requested.
	if w2["inputs"] != nil || w2["output"] != nil {
		t.Fatalf("inputs/output = %v / %v, want null without expand", w2["inputs"], w2["output"])
	}

	expanded := env.call(http.MethodGet, "/api/pt/workflows?ids=w1&expand_input=1&expand_output=1", "", http.StatusOK)
	w1 := expanded["items"].([]any)[0].(map[string]any)
	if in, ok := w1["inputs"].(map[string]any); !ok || in["n"] != float64(1) {
		t.Fatalf("inputs must be parsed JSON, got %#v", w1["inputs"])
	}
	if out, ok := w1["output"].(map[string]any); !ok || out["ok"] != true {
		t.Fatalf("output must be parsed JSON, got %#v", w1["output"])
	}
}

func TestListWorkflowsFilters(t *testing.T) {
	env := newTestEnv(t)
	base := env.seed()

	env.wantIDs("/api/pt/workflows?status=ERROR,ENQUEUED&sort=created_at_epoch_ms", "w2", "w3")
	env.wantIDs("/api/pt/workflows?status=SUCCESS", "w1")
	env.wantIDs("/api/pt/workflows?name=Alpha,Gamma&sort=created_at_epoch_ms", "w1", "w3")
	env.wantIDs("/api/pt/workflows?q=AL&sort=created_at_epoch_ms", "w1", "w4")
	env.wantIDs("/api/pt/workflows?tag=b&sort=created_at_epoch_ms", "w2", "w4")
	env.wantIDs("/api/pt/workflows?tag=a,b&sort=created_at_epoch_ms", "w1", "w2", "w4")
	env.wantIDs("/api/pt/workflows?queue=q1&sort=created_at_epoch_ms", "w1", "w2")
	env.wantIDs("/api/pt/workflows?parent=w1", "w2")
	env.wantIDs("/api/pt/workflows?ids=w4,w3,missing&sort=created_at_epoch_ms", "w3", "w4")
	env.wantIDs("/api/pt/workflows?created_from="+itoa(base+1000)+"&created_to="+itoa(base+3000)+"&sort=created_at_epoch_ms", "w2", "w3")
	env.wantIDs("/api/pt/workflows?status=PENDING&tag=b&q=alp", "w4")
	env.wantIDs("/api/pt/workflows?status=NOPE")
}

func TestListWorkflowsSortAndPagination(t *testing.T) {
	env := newTestEnv(t)
	env.seed()

	env.wantIDs("/api/pt/workflows?sort=-created_at_epoch_ms", "w4", "w3", "w2", "w1")
	env.wantIDs("/api/pt/workflows?sort=-created_at", "w4", "w3", "w2", "w1")
	env.wantIDs("/api/pt/workflows?sort=name", "w1", "w4", "w2", "w3")
	env.wantIDs("/api/pt/workflows?sort=-name", "w3", "w2", "w4", "w1")
	env.wantIDs("/api/pt/workflows?sort=status&perPage=4", "w3", "w2", "w4", "w1")
	env.wantIDs("/api/pt/workflows?sort=updated_at_epoch_ms&ids=w3,w4", "w3", "w4")

	resp := env.wantIDs("/api/pt/workflows?sort=created_at_epoch_ms&page=2&perPage=3", "w4")
	if resp["page"] != float64(2) || resp["perPage"] != float64(3) || resp["totalItems"] != float64(4) || resp["totalPages"] != float64(2) {
		t.Fatalf("envelope = %v", resp)
	}
	resp = env.wantIDs("/api/pt/workflows?sort=created_at_epoch_ms&page=9&perPage=3")
	if resp["totalItems"] != float64(4) {
		t.Fatalf("totalItems past the end = %v", resp["totalItems"])
	}
	if items, ok := resp["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("items must be an empty array, got %#v", resp["items"])
	}

	for _, url := range []string{
		"/api/pt/workflows?sort=bogus", "/api/pt/workflows?page=0", "/api/pt/workflows?page=x",
		"/api/pt/workflows?perPage=0", "/api/pt/workflows?created_from=abc", "/api/pt/workflows?created_to=-1",
	} {
		env.call(http.MethodGet, url, "", http.StatusBadRequest)
	}
}

func TestGetWorkflow(t *testing.T) {
	env := newTestEnv(t)
	env.seed()

	rec := env.call(http.MethodGet, "/api/pt/workflows/w1", "", http.StatusOK)
	if rec["id"] != "w1" || rec["collectionName"] != "pt_workflow_status" || rec["status"] != "SUCCESS" || rec["summary"] != "first" {
		t.Fatalf("record = %v", rec)
	}
	if in, ok := rec["inputs"].(map[string]any); !ok || in["n"] != float64(1) {
		t.Fatalf("inputs = %#v", rec["inputs"])
	}
	if out, ok := rec["output"].(map[string]any); !ok || out["ok"] != true {
		t.Fatalf("output = %#v", rec["output"])
	}
	env.call(http.MethodGet, "/api/pt/workflows/nope", "", http.StatusNotFound)
}

func TestWorkflowStateStaysOutOfPocketBase(t *testing.T) {
	env := newTestEnv(t)
	env.seed()
	for _, table := range []string{"pt_workflow_status", "pt_operation_outputs", "pt_notifications", "pt_workflow_events", "pt_workflow_events_history", "pt_kv"} {
		var n int
		if err := env.app.DB().NewQuery("SELECT COUNT(*) FROM " + table).Row(&n); err != nil || n != 0 {
			t.Fatalf("%s has %d rows in PocketBase (err %v), want 0", table, n, err)
		}
	}
}

func TestKVCRUD(t *testing.T) {
	env := newTestEnv(t)

	created := env.call(http.MethodPost, "/api/pt/kv", `{"key":"app.limits","value":{"max":3},"schema":{"type":"object"}}`, http.StatusOK)
	id, _ := created["id"].(string)
	if id == "" || created["collectionName"] != "pt_kv" || created["key"] != "app.limits" {
		t.Fatalf("created = %v", created)
	}
	if v, ok := created["value"].(map[string]any); !ok || v["max"] != float64(3) {
		t.Fatalf("value must be parsed JSON, got %#v", created["value"])
	}
	if s, ok := created["schema"].(map[string]any); !ok || s["type"] != "object" {
		t.Fatalf("schema must be parsed JSON, got %#v", created["schema"])
	}
	if created["updated_at_epoch_ms"].(float64) == 0 {
		t.Fatalf("updated_at_epoch_ms missing: %v", created)
	}
	env.call(http.MethodPost, "/api/pt/kv", `{"key":"plain","value":"text"}`, http.StatusOK)
	env.call(http.MethodPost, "/api/pt/kv", `{"key":"other","value":1}`, http.StatusOK)

	list := env.call(http.MethodGet, "/api/pt/kv", "", http.StatusOK)
	if got := itemIDs(t, list); len(got) != 3 || list["totalItems"] != float64(3) || list["totalPages"] != float64(1) {
		t.Fatalf("list = %v", list)
	}
	items := list["items"].([]any)
	if items[0].(map[string]any)["key"] != "app.limits" || items[1].(map[string]any)["key"] != "other" {
		t.Fatalf("items must be ordered by key: %v", items)
	}
	if plain := items[2].(map[string]any); plain["value"] != "text" || plain["schema"] != nil {
		t.Fatalf("plain = %v", plain)
	}
	filtered := env.call(http.MethodGet, "/api/pt/kv?q=app.", "", http.StatusOK)
	if got := itemIDs(t, filtered); len(got) != 1 || got[0] != id || filtered["totalItems"] != float64(1) {
		t.Fatalf("q filter = %v", filtered)
	}
	paged := env.call(http.MethodGet, "/api/pt/kv?page=2&perPage=2", "", http.StatusOK)
	if got := itemIDs(t, paged); len(got) != 1 || paged["totalPages"] != float64(2) {
		t.Fatalf("paging = %v", paged)
	}

	got := env.call(http.MethodGet, "/api/pt/kv/"+id, "", http.StatusOK)
	if got["key"] != "app.limits" {
		t.Fatalf("get = %v", got)
	}

	// PATCH value only: schema untouched.
	updated := env.call(http.MethodPatch, "/api/pt/kv/"+id, `{"value":{"max":9},"updated_at_epoch_ms":1}`, http.StatusOK)
	if v := updated["value"].(map[string]any); v["max"] != float64(9) || updated["id"] != id {
		t.Fatalf("updated = %v", updated)
	}
	if s, ok := updated["schema"].(map[string]any); !ok || s["type"] != "object" {
		t.Fatalf("schema must be kept by a value-only patch, got %#v", updated["schema"])
	}
	// PATCH schema only: value untouched; null removes the schema.
	updated = env.call(http.MethodPatch, "/api/pt/kv/"+id, `{"schema":{"type":"array"}}`, http.StatusOK)
	if s := updated["schema"].(map[string]any); s["type"] != "array" || updated["value"].(map[string]any)["max"] != float64(9) {
		t.Fatalf("updated = %v", updated)
	}
	updated = env.call(http.MethodPatch, "/api/pt/kv/"+id, `{"schema":null}`, http.StatusOK)
	if updated["schema"] != nil {
		t.Fatalf("schema = %#v, want null", updated["schema"])
	}
	// The same entry is visible through the runtime-facing store.
	env.call(http.MethodPatch, "/api/pt/kv/"+id, `{"key":"renamed"}`, http.StatusBadRequest)
	env.call(http.MethodPatch, "/api/pt/kv/"+id, `{"value":null}`, http.StatusBadRequest)
	env.call(http.MethodPatch, "/api/pt/kv/missing", `{"value":1}`, http.StatusNotFound)

	env.call(http.MethodDelete, "/api/pt/kv/"+id, "", http.StatusNoContent)
	env.call(http.MethodGet, "/api/pt/kv/"+id, "", http.StatusNotFound)
	env.call(http.MethodDelete, "/api/pt/kv/"+id, "", http.StatusNotFound)
	if left := env.call(http.MethodGet, "/api/pt/kv", "", http.StatusOK); left["totalItems"] != float64(2) {
		t.Fatalf("after delete = %v", left)
	}
}

func TestKVCreateValidation(t *testing.T) {
	env := newTestEnv(t)
	env.call(http.MethodPost, "/api/pt/kv", `{"key":"k","value":1}`, http.StatusOK)
	for name, body := range map[string]string{
		"duplicate key": `{"key":"k","value":2}`,
		"missing key":   `{"value":2}`,
		"empty key":     `{"key":"","value":2}`,
		"key not text":  `{"key":5,"value":2}`,
		"missing value": `{"key":"x"}`,
		"null value":    `{"key":"x","value":null}`,
		"not json":      `not json`,
	} {
		if status, raw := env.request(http.MethodPost, "/api/pt/kv", body, true); status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", name, status, raw)
		}
	}
	if list := env.call(http.MethodGet, "/api/pt/kv", "", http.StatusOK); list["totalItems"] != float64(1) {
		t.Fatalf("rejected writes must not create entries: %v", list)
	}
}

func TestQueueStatsAndCalendarUseSystemDatabase(t *testing.T) {
	env := newTestEnv(t)
	base := env.seed()

	stats := env.call(http.MethodGet, "/api/pt/queues/q1/stats", "", http.StatusOK)
	if stats["completed"] != float64(1) || stats["failed"] != float64(1) || stats["enqueued"] != float64(0) || stats["running"] != float64(0) {
		t.Fatalf("q1 stats = %v", stats)
	}
	stats = env.call(http.MethodGet, "/api/pt/queues/q2/stats", "", http.StatusOK)
	if stats["enqueued"] != float64(1) || stats["completed"] != float64(0) {
		t.Fatalf("q2 stats = %v", stats)
	}

	status, raw := env.request(http.MethodGet, "/api/pt/calendar?from_ms="+itoa(base)+"&to_ms="+itoa(base+10_000)+"&bucket_mins=60", "", true)
	if status != http.StatusOK {
		t.Fatalf("calendar = %d: %s", status, raw)
	}
	var buckets []map[string]any
	if err := json.Unmarshal(raw, &buckets); err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 1 || buckets[0]["success"] != float64(1) || buckets[0]["error"] != float64(1) || buckets[0]["cancelled"] != float64(0) {
		t.Fatalf("buckets = %v", buckets)
	}

	status, raw = env.request(http.MethodGet, "/api/pt/calendar?from_ms="+itoa(base)+"&to_ms="+itoa(base+10_000)+"&bucket_mins=60&name=Beta&status=ERROR&tag=b", "", true)
	if status != http.StatusOK || !strings.Contains(string(raw), `"error":1`) || strings.Contains(string(raw), `"success":1`) {
		t.Fatalf("filtered calendar = %d: %s", status, raw)
	}
	env.call(http.MethodGet, "/api/pt/calendar?from_ms=1", "", http.StatusBadRequest)
}

func TestStepsTreeUsesSystemDatabase(t *testing.T) {
	env := newTestEnv(t)
	env.seed()
	started := time.Now().UnixMilli()
	for i, name := range []string{"first", "second"} {
		in := turbine.RecordOperationStartInput{WorkflowUUID: "w1", FunctionID: i + 1, FunctionName: name, StartedAt: started + int64(i)*500}
		if err := env.db.RecordOperationStart(ctxBG, in); err != nil {
			t.Fatal(err)
		}
		if err := env.db.RecordOperationResult(ctxBG, turbine.RecordOperationResultInput{
			WorkflowUUID: "w1", FunctionID: i + 1, FunctionName: name, Output: ptr(`"o"`),
			StartedAt: in.StartedAt, EndedAt: in.StartedAt + 100,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.db.RecordChildWorkflow(ctxBG, turbine.RecordChildWorkflowInput{WorkflowUUID: "w1", FunctionID: 3, ChildWorkflowID: "w2"}); err != nil {
		t.Fatal(err)
	}

	tree := env.call(http.MethodGet, "/api/pt/workflows/w1/steps-tree", "", http.StatusOK)
	if tree["workflowStatus"] != "SUCCESS" {
		t.Fatalf("tree = %v", tree)
	}
	nodes := tree["nodes"].([]any)
	if len(nodes) != 4 { // three steps and the result
		t.Fatalf("nodes = %v", nodes)
	}
	child := nodes[2].(map[string]any)
	if child["type"] != "child-workflow" || child["childWorkflowId"] != "w2" {
		t.Fatalf("child node = %v", child)
	}
	if first := nodes[0].(map[string]any); first["name"] != "first" || first["status"] != "success" || first["output"] != `"o"` {
		t.Fatalf("first node = %v", first)
	}
	env.call(http.MethodGet, "/api/pt/workflows/nope/steps-tree", "", http.StatusNotFound)
}

func TestApproveWorkflowChecksSystemDatabase(t *testing.T) {
	env := newTestEnv(t)
	env.seed()
	env.call(http.MethodPost, "/api/pt/workflows/nope/approve", `{"approved":true}`, http.StatusNotFound)
	env.call(http.MethodPost, "/api/pt/workflows/w4/approve", `{"approved":true}`, http.StatusBadRequest)

	if err := env.db.UpdateAppStatus(ctxBG, turbine.UpdateAppStatusInput{WorkflowID: "w4", AppStatus: turbine.AppStatusWaitingForApproval, AppStatusColor: "yellow"}); err != nil {
		t.Fatal(err)
	}
	env.call(http.MethodPost, "/api/pt/workflows/w4/approve", `{"approved":true,"comment":"ok"}`, http.StatusOK)
	msg, err := env.db.Recv(ctxBG, turbine.RecvInput{WorkflowUUID: "w4", Topic: "pt.approval"})
	if err != nil || msg == nil || !strings.Contains(*msg, `"Approved":true`) && !strings.Contains(strings.ToLower(*msg), `"approved":true`) {
		t.Fatalf("approval message = %v, %v", msg, err)
	}
}

func TestDeleteWorkflow(t *testing.T) {
	env := newTestEnv(t)
	env.seed()

	env.call(http.MethodDelete, "/api/pt/workflows/nope", "", http.StatusNotFound)
	// w3 is ENQUEUED and w4 PENDING: cancel first.
	env.call(http.MethodDelete, "/api/pt/workflows/w3", "", http.StatusConflict)
	env.call(http.MethodDelete, "/api/pt/workflows/w4", "", http.StatusConflict)
	env.call(http.MethodGet, "/api/pt/workflows/w3", "", http.StatusOK)

	// A product of the workflow goes away with it.
	col, err := env.app.FindCollectionByNameOrId("pt_products")
	if err != nil {
		t.Fatal(err)
	}
	prod := core.NewRecord(col)
	prod.Set("workflow_id", "w1")
	prod.Set("file_name", "a.txt")
	prod.Set("status", "stored")
	if err := env.app.SaveNoValidate(prod); err != nil {
		t.Fatal(err)
	}

	env.call(http.MethodDelete, "/api/pt/workflows/w1", "", http.StatusNoContent)
	env.call(http.MethodGet, "/api/pt/workflows/w1", "", http.StatusNotFound)
	env.call(http.MethodGet, "/api/pt/workflows/w2", "", http.StatusOK)
	if _, err := env.app.FindRecordById("pt_products", prod.Id); err == nil {
		t.Fatal("product of the deleted workflow was kept")
	}
	env.call(http.MethodDelete, "/api/pt/workflows/w1", "", http.StatusNotFound)

	if code, _ := env.request(http.MethodDelete, "/api/pt/workflows/w2", "", false); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("unauthenticated delete = %d", code)
	}
}

func TestCancelWorkflowNotFound(t *testing.T) {
	env := newTestEnv(t)
	env.seed()

	env.call(http.MethodPost, "/api/pt/workflows/nope/cancel", "", http.StatusNotFound)
	env.call(http.MethodPost, "/api/pt/workflows/w3/cancel", "", http.StatusOK)
}
